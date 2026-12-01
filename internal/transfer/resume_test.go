package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbxv1 "dropboxlike/proto/dbx/v1"
)

// blockServer serves blocks by hex hash and counts the requests; a block
// listed in fail answers 500 until cleared.
type blockServer struct {
	mu     sync.Mutex
	blocks map[string][]byte
	gets   map[string]int
	fail   map[string]bool
	gone   bool // GetBlockURLs answers NotFound
	srv    *httptest.Server
}

func newBlockServer(t *testing.T) *blockServer {
	s := &blockServer{blocks: map[string][]byte{}, gets: map[string]int{}, fail: map[string]bool{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k := r.URL.Path[1:]
		s.mu.Lock()
		s.gets[k]++
		data, fail := s.blocks[k], s.fail[k]
		s.mu.Unlock()
		if fail {
			http.Error(w, "nope", http.StatusBadRequest) // permanent: no retry delay
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *blockServer) add(data []byte) *dbxv1.BlockRef {
	sum := sha256.Sum256(data)
	s.mu.Lock()
	s.blocks[hex.EncodeToString(sum[:])] = data
	s.mu.Unlock()
	return &dbxv1.BlockRef{Hash: sum[:], Size: int64(len(data))}
}

func (s *blockServer) GetBlockURLs(_ context.Context, req *dbxv1.GetBlockURLsRequest, _ ...grpc.CallOption) (*dbxv1.GetBlockURLsResponse, error) {
	if s.gone {
		return nil, status.Error(codes.NotFound, "revision gone")
	}
	resp := &dbxv1.GetBlockURLsResponse{}
	for _, h := range req.GetHashes() {
		resp.Blocks = append(resp.Blocks, &dbxv1.BlockTransfer{Hash: h, Method: http.MethodGet, Url: s.srv.URL + "/" + hex.EncodeToString(h)})
	}
	return resp, nil
}

func (s *blockServer) count(b *dbxv1.BlockRef) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets[hex.EncodeToString(b.GetHash())]
}

type fakeBlocks struct {
	dbxv1.BlockServiceClient
	*blockServer
}

func (f fakeBlocks) GetBlockURLs(ctx context.Context, req *dbxv1.GetBlockURLsRequest, opts ...grpc.CallOption) (*dbxv1.GetBlockURLsResponse, error) {
	return f.blockServer.GetBlockURLs(ctx, req, opts...)
}

type memStore struct {
	mu sync.Mutex
	m  map[string]Partial
}

func (s *memStore) LoadPartial(id string) (*Partial, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.m[id]; ok {
		return &p, nil
	}
	return nil, nil
}

func (s *memStore) SavePartial(id string, p Partial) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[id] = p
	return nil
}

func (s *memStore) DeletePartial(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, id)
	return nil
}

func TestFetchResumable(t *testing.T) {
	bs := newBlockServer(t)
	rng := rand.New(rand.NewPCG(1, 2))
	var want []byte
	e := &dbxv1.FileEntry{FileId: "f1", Rev: 7}
	var refs []*dbxv1.BlockRef
	for i := range 6 {
		data := make([]byte, 1000+i*100)
		for j := range data {
			data[j] = byte(rng.Uint32())
		}
		refs = append(refs, bs.add(data))
		want = append(want, data...)
	}
	// A repeated block is fetched once and written twice.
	e.Blocks = append(append([]*dbxv1.BlockRef{}, refs...), refs[0])
	want = append(want, want[:refs[0].GetSize()]...)
	e.Size = int64(len(want))

	tmp := t.TempDir()
	store := &memStore{m: map[string]Partial{}}
	d := &Downloader{Blocks: fakeBlocks{blockServer: bs}, HTTP: NewHTTPClient(), Parallel: 1}

	// First attempt: one block fails, the rest are kept.
	bs.fail[hex.EncodeToString(refs[4].GetHash())] = true
	if _, err := d.FetchResumable(context.Background(), e, tmp, store); err == nil {
		t.Fatal("want an error")
	}
	p := store.m["f1"]
	if p.Rev != 7 || p.Name != PartialName("f1") || len(p.Done) == 0 || len(p.Done) > 5 {
		t.Fatalf("progress = rev %d name %q done %d", p.Rev, p.Name, len(p.Done))
	}
	if _, err := os.Stat(filepath.Join(tmp, p.Name)); err != nil {
		t.Fatalf("partial file: %v", err)
	}
	doneBefore := len(p.Done)

	// Corrupt one recorded block on disk: it must be fetched again.
	f, _ := os.OpenFile(filepath.Join(tmp, p.Name), os.O_RDWR, 0)
	_, _ = f.WriteAt([]byte{0xff ^ want[0]}, 0)
	f.Close()

	bs.fail = map[string]bool{}
	before := map[int]int{}
	for i, r := range refs {
		before[i] = bs.count(r)
	}
	got, err := d.FetchResumable(context.Background(), e, tmp, store)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(got)
	if !bytes.Equal(b, want) {
		t.Fatal("resumed download differs")
	}
	if _, ok := store.m["f1"]; ok {
		t.Fatal("progress kept after success")
	}
	refetched := 0
	for i, r := range refs {
		refetched += bs.count(r) - before[i]
	}
	// Only the blocks not done, plus the corrupted block 0, again.
	if want := len(refs) - doneBefore + 1; refetched != want {
		t.Fatalf("fetched %d blocks on resume, want %d", refetched, want)
	}
	os.Remove(got)

	// A new revision starts over; a vanished revision drops the partial.
	bs.fail[hex.EncodeToString(refs[2].GetHash())] = true
	_, _ = d.FetchResumable(context.Background(), e, tmp, store)
	e2 := &dbxv1.FileEntry{FileId: "f1", Rev: 8, Blocks: e.Blocks, Size: e.Size}
	bs.gone = true
	if _, err := d.FetchResumable(context.Background(), e2, tmp, store); status.Code(err) != codes.NotFound {
		t.Fatalf("gone revision: %v", err)
	}
	if _, ok := store.m["f1"]; ok {
		t.Fatal("progress kept for a revision that is gone")
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Fatalf("left in tmp: %v", left)
	}
}

func TestLimits(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 256<<10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			_, _ = io.Copy(io.Discard, r.Body)
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	l := NewLimits()
	c := NewLimitedHTTPClient(l)
	get := func() time.Duration {
		start := time.Now()
		resp, err := c.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if n != int64(len(payload)) {
			t.Fatalf("read %d bytes", n)
		}
		return time.Since(start)
	}
	put := func() time.Duration {
		start := time.Now()
		req, _ := http.NewRequest(http.MethodPut, srv.URL, bytes.NewReader(payload))
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return time.Since(start)
	}
	if d := get(); d > 500*time.Millisecond {
		t.Fatalf("unlimited download took %v", d)
	}
	// 256 KiB at 512 KiB/s, after a 64 KiB burst: about 375 ms.
	l.Set(0, 512<<10)
	if d := get(); d < 300*time.Millisecond || d > 2*time.Second {
		t.Fatalf("limited download took %v", d)
	}
	if d := put(); d > 500*time.Millisecond {
		t.Fatalf("upload limited by the download limit: %v", d)
	}
	l.Set(512<<10, 0)
	if d := put(); d < 300*time.Millisecond || d > 2*time.Second {
		t.Fatalf("limited upload took %v", d)
	}
	if up, down := l.Get(); up != 512<<10 || down != 0 {
		t.Fatalf("Get = %d %d", up, down)
	}
}

func TestLimitedParallel(t *testing.T) {
	l := NewLimits()
	d := &Downloader{HTTP: NewLimitedHTTPClient(l)}
	u := &Uploader{HTTP: NewLimitedHTTPClient(l), Parallel: 6}
	if d.parallel() != DefaultDownloadParallel || u.parallel() != 6 {
		t.Fatal("unlimited parallelism changed")
	}
	l.Set(10<<20, 2<<20)
	if d.parallel() != 1 || u.parallel() != 2 {
		t.Fatalf("limited: down %d up %d", d.parallel(), u.parallel())
	}
	if (&Downloader{HTTP: NewHTTPClient()}).parallel() != DefaultDownloadParallel {
		t.Fatal("plain client")
	}
}
