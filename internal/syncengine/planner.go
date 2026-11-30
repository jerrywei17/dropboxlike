// Package syncengine is the desktop client's sync engine (design.md §7):
// a pure three-way Planner over the Local, Remote and Synced trees, an
// executor that carries out its operations, and the cycle that ties them
// to the server and the local disk (§7.8).
package syncengine

import (
	"bytes"
	"cmp"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"dropboxlike/internal/dbxpath"
	"dropboxlike/internal/localdb"
)

// LocalNode is an entry of the Local tree, built by scanning the disk.
type LocalNode struct {
	Path  string // namespace path, NFC
	IsDir bool
	Stat  localdb.Stat
	Hash  []byte // content hash; nil for folders
	// Busy marks a file that changed while it was being hashed. Nothing
	// is done to or because of it until it settles.
	Busy bool
}

// OpKind is what an Op does.
type OpKind int

const (
	// OpMoveRemote moves FileID (at Remote.Path) to To on the server.
	OpMoveRemote OpKind = iota
	// OpMoveLocal renames Local.Path to To. FileID is empty for a local
	// add moved out of the way (conflict copy).
	OpMoveLocal
	// OpDeleteRemote deletes FileID on the server with parent_rev Remote.Rev.
	OpDeleteRemote
	// OpDeleteLocal deletes Local.Path if it is still as scanned.
	OpDeleteLocal
	// OpForget drops FileID from the Synced tree; it is gone on both sides.
	OpForget
	// OpMkdirLocal creates the folder Remote locally.
	OpMkdirLocal
	// OpCreateFolder creates the local folder Local on the server.
	OpCreateFolder
	// OpDownload writes Remote to Remote.Path, replacing Local if set
	// (which must still be as scanned), else only if nothing is there.
	OpDownload
	// OpUpload commits Local: a new revision of FileID based on
	// Remote.Rev, or a new file when FileID is empty.
	OpUpload
	// OpLink records Remote and Local as in sync without transferring.
	OpLink
	// OpConflict renames Local to To (a conflict copy), then fetches
	// Remote into the freed path.
	OpConflict
)

var opNames = [...]string{"move-remote", "move-local", "delete-remote", "delete-local", "forget",
	"mkdir-local", "create-folder", "download", "upload", "link", "conflict"}

func (k OpKind) String() string { return opNames[k] }

// Op is one planned operation.
type Op struct {
	Kind   OpKind
	FileID string // the identity the op is about; may be empty for local adds
	// Replaces is a Synced entry the op's result supersedes (a file or
	// folder re-created under a new id after the other side deleted it).
	Replaces string
	To       string // target path of moves and conflict copies
	Local    *LocalNode
	Remote   *localdb.RemoteEntry
	Synced   *localdb.SyncedEntry
}

// Path is the path an op is primarily about, for ordering.
func (o Op) Path() string {
	switch {
	case o.Kind == OpMoveRemote || o.Kind == OpDeleteRemote || o.Kind == OpMkdirLocal || o.Kind == OpDownload:
		return o.Remote.Path
	case o.Local != nil:
		return o.Local.Path
	case o.Remote != nil:
		return o.Remote.Path
	case o.Synced != nil:
		return o.Synced.Path
	}
	return ""
}

func (o Op) String() string {
	s := o.Kind.String()
	if o.FileID != "" {
		s += " " + o.FileID
	}
	return s
}

// IsMove reports whether the op renames something.
func (o Op) IsMove() bool { return o.Kind == OpMoveRemote || o.Kind == OpMoveLocal }

// IsDelete reports whether the op deletes something (mass-delete check).
func (o Op) IsDelete() bool { return o.Kind == OpDeleteRemote || o.Kind == OpDeleteLocal }

// PlanInput is everything the Planner looks at.
type PlanInput struct {
	Local  map[string]*LocalNode          // by path_lower
	Remote map[string]localdb.RemoteEntry // by file_id
	Synced map[string]localdb.SyncedEntry // by file_id
	Device string                         // for conflict copy names
	Now    time.Time
}

// Plan returns the operations that bring Local and Remote together,
// following design.md §7.2 and §7.8. It is a pure function of its input.
//
// If any moves are planned, only moves (and folder creations they may
// need) are worth running this round; see Schedule.
func Plan(in PlanInput) []Op {
	p := newPlanner(in)
	p.claimLocal()
	p.planIdentities()
	p.planFolderDeletes()
	p.planRemoteAdds()
	p.planLocalAdds()
	p.resolveMoveTargets()
	return p.ops
}

type planner struct {
	in PlanInput

	localKeys    []string          // sorted path_lower of Local
	syncedByPath map[string]string // path_lower → file_id
	remoteByPath map[string]string // path_lower → file_id
	remotePaths  []string          // sorted path_lower of Remote
	claim        map[string]*LocalNode
	claimedPath  map[string]string // path_lower of claimed local → file_id
	consumed     map[string]bool   // local path_lower handled by a remote add
	remoteDoomed map[string]bool   // file_id planned for remote deletion
	localDoomed  map[string]bool   // local path_lower planned for local deletion
	remoteDirs   []string          // file_ids: synced folder gone locally, decide later
	localDirs    []string          // file_ids: synced folder gone remotely, decide later
	recreated    map[string]bool   // local path_lower re-created on the server
	remoteAdds   []string          // file_ids present remotely, not synced
	takenNames   map[string]bool   // conflict copy names chosen in this plan
	movingOutL   map[string]string // local path_lower → target, for planned local moves
	movingOutR   map[string]string // file_id → target, for planned remote moves
	ops          []Op
}

func newPlanner(in PlanInput) *planner {
	p := &planner{
		in:           in,
		syncedByPath: map[string]string{},
		remoteByPath: map[string]string{},
		claim:        map[string]*LocalNode{},
		claimedPath:  map[string]string{},
		consumed:     map[string]bool{},
		remoteDoomed: map[string]bool{},
		localDoomed:  map[string]bool{},
		recreated:    map[string]bool{},
		takenNames:   map[string]bool{},
		movingOutL:   map[string]string{},
		movingOutR:   map[string]string{},
	}
	for k := range in.Local {
		p.localKeys = append(p.localKeys, k)
	}
	sort.Strings(p.localKeys)
	for _, id := range sortedIDs(in.Synced, func(e localdb.SyncedEntry) string { return e.Path }) {
		p.syncedByPath[dbxpath.Lower(in.Synced[id].Path)] = id
	}
	for _, id := range sortedIDs(in.Remote, func(e localdb.RemoteEntry) string { return e.Path }) {
		l := dbxpath.Lower(in.Remote[id].Path)
		if _, dup := p.remoteByPath[l]; !dup {
			p.remotePaths = append(p.remotePaths, l)
		}
		p.remoteByPath[l] = id
	}
	sort.Strings(p.remotePaths)
	return p
}

// sortedIDs returns map keys ordered by path (then id), for determinism.
func sortedIDs[E any](m map[string]E, pathOf func(E) string) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(cmp.Compare(dbxpath.Lower(pathOf(m[a])), dbxpath.Lower(pathOf(m[b]))), cmp.Compare(a, b))
	})
	return ids
}

func (p *planner) add(op Op) {
	switch {
	case op.Kind == OpMoveLocal && op.FileID != "":
		p.movingOutL[dbxpath.Lower(op.Local.Path)] = dbxpath.Lower(op.To)
	case op.Kind == OpMoveRemote:
		p.movingOutR[op.FileID] = dbxpath.Lower(op.To)
	}
	p.ops = append(p.ops, op)
}

// claimLocal gives local nodes the identity of a Synced entry: first by
// path (same type), then by inode for entries whose old path is gone,
// which detects local renames (design.md §6.5, §7.8).
func (p *planner) claimLocal() {
	for _, k := range p.localKeys {
		l := p.in.Local[k]
		if id, ok := p.syncedByPath[k]; ok && p.in.Synced[id].IsDir == l.IsDir {
			p.claim[id], p.claimedPath[k] = l, id
		}
	}
	byInode := map[uint64]string{}
	ambiguous := map[uint64]bool{}
	for _, id := range sortedIDs(p.in.Synced, func(e localdb.SyncedEntry) string { return e.Path }) {
		ino := p.in.Synced[id].Local.Inode
		if ino == 0 || p.claim[id] != nil {
			continue
		}
		if _, dup := byInode[ino]; dup {
			ambiguous[ino] = true
		}
		byInode[ino] = id
	}
	for _, k := range p.localKeys {
		l := p.in.Local[k]
		if _, done := p.claimedPath[k]; done || l.Stat.Inode == 0 || ambiguous[l.Stat.Inode] {
			continue
		}
		id, ok := byInode[l.Stat.Inode]
		if !ok || p.claim[id] != nil || p.in.Synced[id].IsDir != l.IsDir {
			continue
		}
		p.claim[id], p.claimedPath[k] = l, id
	}
}

func (p *planner) planIdentities() {
	for _, id := range sortedIDs(p.in.Synced, func(e localdb.SyncedEntry) string { return e.Path }) {
		s := p.in.Synced[id]
		p.planSynced(id, &s)
	}
	for _, id := range sortedIDs(p.in.Remote, func(e localdb.RemoteEntry) string { return e.Path }) {
		if _, synced := p.in.Synced[id]; !synced {
			p.remoteAdds = append(p.remoteAdds, id)
		}
	}
}

func (p *planner) remote(id string) (*localdb.RemoteEntry, bool) {
	r, ok := p.in.Remote[id]
	return &r, ok
}

// planSynced decides for an identity both sides once agreed on.
func (p *planner) planSynced(id string, s *localdb.SyncedEntry) {
	l := p.claim[id]
	r, hasR := p.remote(id)
	if l != nil && l.Busy {
		return
	}
	switch {
	case l == nil && !hasR:
		p.add(Op{Kind: OpForget, FileID: id, Synced: s})

	case l == nil: // deleted locally
		switch {
		case r.IsDir:
			p.remoteDirs = append(p.remoteDirs, id)
		case !bytes.Equal(r.ContentHash, s.ContentHash):
			p.add(Op{Kind: OpDownload, FileID: id, Remote: r, Synced: s}) // modify wins
		default:
			p.remoteDoomed[id] = true
			p.add(Op{Kind: OpDeleteRemote, FileID: id, Remote: r, Synced: s})
		}

	case !hasR: // deleted remotely
		switch {
		case l.IsDir:
			p.localDirs = append(p.localDirs, id)
		case !bytes.Equal(l.Hash, s.ContentHash):
			// Modify wins: upload as a new file at the local path.
			p.recreated[dbxpath.Lower(l.Path)] = true
			p.add(Op{Kind: OpUpload, Replaces: id, Local: l, Synced: s})
		default:
			p.localDoomed[dbxpath.Lower(l.Path)] = true
			p.add(Op{Kind: OpDeleteLocal, FileID: id, Local: l, Synced: s})
		}

	default:
		p.planBoth(id, s, l, r)
	}
}

// planBoth handles an identity present on both sides.
func (p *planner) planBoth(id string, s *localdb.SyncedEntry, l *LocalNode, r *localdb.RemoteEntry) {
	movedL, movedR := l.Path != s.Path, r.Path != s.Path
	switch {
	case movedR && (!movedL || l.Path != r.Path):
		// Remote renamed it (if both did, to different names, the remote
		// name wins). Content follows next round.
		p.add(Op{Kind: OpMoveLocal, FileID: id, To: r.Path, Local: l, Remote: r, Synced: s})
		return
	case movedL && !movedR:
		to := l.Path
		if other, taken := p.remoteByPath[dbxpath.Lower(to)]; taken && other != id {
			// The target is taken on the server: step aside locally.
			p.add(Op{Kind: OpMoveLocal, FileID: id, To: p.conflictName(l.Path), Local: l, Remote: r, Synced: s})
			return
		}
		p.add(Op{Kind: OpMoveRemote, FileID: id, To: to, Local: l, Remote: r, Synced: s})
		return
	}
	// Same path on both sides (possibly both renamed to it).
	if l.IsDir {
		if movedL || l.Stat.Inode != s.Local.Inode || r.Rev != s.Rev {
			p.add(Op{Kind: OpLink, FileID: id, Local: l, Remote: r, Synced: s})
		}
		return
	}
	changedL := !bytes.Equal(l.Hash, s.ContentHash)
	changedR := !bytes.Equal(r.ContentHash, s.ContentHash)
	switch {
	case !changedL && !changedR:
		if movedL || l.Stat != s.Local || r.Rev != s.Rev {
			p.add(Op{Kind: OpLink, FileID: id, Local: l, Remote: r, Synced: s})
		}
	case changedL && !changedR:
		p.add(Op{Kind: OpUpload, FileID: id, Local: l, Remote: r, Synced: s})
	case !changedL && changedR:
		p.add(Op{Kind: OpDownload, FileID: id, Local: l, Remote: r, Synced: s})
	case bytes.Equal(l.Hash, r.ContentHash):
		p.add(Op{Kind: OpLink, FileID: id, Local: l, Remote: r, Synced: s})
	default:
		p.add(Op{Kind: OpConflict, FileID: id, To: p.conflictName(l.Path), Local: l, Remote: r, Synced: s})
	}
}

// planFolderDeletes decides folders deleted on one side: the folder goes
// too unless something under it on the other side is kept, in which case
// it is re-created on the deleting side (design.md §7.8).
func (p *planner) planFolderDeletes() {
	// Deepest first, so nested decisions are known.
	byDepth := func(ids []string, pathOf func(string) string) {
		slices.SortFunc(ids, func(a, b string) int {
			return cmp.Or(cmp.Compare(depth(pathOf(b)), depth(pathOf(a))), cmp.Compare(pathOf(a), pathOf(b)))
		})
	}

	byDepth(p.remoteDirs, func(id string) string { return p.in.Remote[id].Path })
	for _, id := range p.remoteDirs {
		r, _ := p.remote(id)
		s := p.in.Synced[id]
		if p.remoteSubtreeKept(r.Path) {
			p.add(Op{Kind: OpMkdirLocal, FileID: id, Remote: r, Synced: &s})
			continue
		}
		p.remoteDoomed[id] = true
		p.add(Op{Kind: OpDeleteRemote, FileID: id, Remote: r, Synced: &s})
	}

	byDepth(p.localDirs, func(id string) string { return p.claim[id].Path })
	for _, id := range p.localDirs {
		l := p.claim[id]
		s := p.in.Synced[id]
		if p.localSubtreeKept(l.Path) {
			p.recreated[dbxpath.Lower(l.Path)] = true
			p.add(Op{Kind: OpCreateFolder, Replaces: id, Local: l, Synced: &s})
			continue
		}
		p.localDoomed[dbxpath.Lower(l.Path)] = true
		p.add(Op{Kind: OpDeleteLocal, FileID: id, Local: l, Synced: &s})
	}
}

func depth(p string) int { return strings.Count(p, "/") }

// remoteSubtreeKept reports whether anything strictly under dir on the
// server stays there: not being deleted, nor moved out by this client.
func (p *planner) remoteSubtreeKept(dir string) bool {
	d := dbxpath.Lower(dir)
	lo, hi := dbxpath.SubtreeRange(d)
	i := sort.SearchStrings(p.remotePaths, lo)
	for ; i < len(p.remotePaths) && p.remotePaths[i] < hi; i++ {
		id := p.remoteByPath[p.remotePaths[i]]
		if to, moving := p.movingOutR[id]; moving && !dbxpath.IsWithin(to, d) {
			continue
		}
		if !p.remoteDoomed[id] {
			return true
		}
	}
	return false
}

// localSubtreeKept reports whether anything strictly under dir locally
// stays there: not being deleted, nor moved out following the server.
func (p *planner) localSubtreeKept(dir string) bool {
	d := dbxpath.Lower(dir)
	lo, hi := dbxpath.SubtreeRange(d)
	i := sort.SearchStrings(p.localKeys, lo)
	for ; i < len(p.localKeys) && p.localKeys[i] < hi; i++ {
		k := p.localKeys[i]
		if to, moving := p.movingOutL[k]; moving && !dbxpath.IsWithin(to, d) {
			continue
		}
		if !p.localDoomed[k] {
			return true
		}
	}
	return false
}

// planRemoteAdds handles server entries this client has never synced.
func (p *planner) planRemoteAdds() {
	for _, id := range p.remoteAdds {
		r, _ := p.remote(id)
		k := dbxpath.Lower(r.Path)
		l, here := p.in.Local[k]
		_, claimed := p.claimedPath[k]
		switch {
		case !here || p.localDoomed[k]:
			// Nothing local, or it is being deleted first this round.
			if r.IsDir {
				p.add(Op{Kind: OpMkdirLocal, FileID: id, Remote: r})
			} else {
				p.add(Op{Kind: OpDownload, FileID: id, Remote: r})
			}
		case l.Busy:
		case claimed && !p.recreated[k]:
			// Another identity is there locally; it is moving or will be
			// sorted out first. Try again next round.
		case !claimed && l.IsDir == r.IsDir && (l.IsDir || bytes.Equal(l.Hash, r.ContentHash)):
			p.consumed[k] = true
			p.add(Op{Kind: OpLink, FileID: id, Local: l, Remote: r})
		default:
			// Different content, a different type, or a local entry being
			// re-created on the server: keep both.
			p.consumed[k] = true
			p.dropRecreate(k, true)
			p.add(Op{Kind: OpConflict, FileID: id, To: p.conflictName(l.Path), Local: l, Remote: r})
		}
	}
}

// dropRecreate removes a planned upload or folder creation of the local
// entry at k, which is about to become a conflict copy instead. With
// forget, its superseded Synced entry is forgotten too.
func (p *planner) dropRecreate(k string, forget bool) {
	if !p.recreated[k] {
		return
	}
	delete(p.recreated, k)
	var forgets []Op
	p.ops = slices.DeleteFunc(p.ops, func(o Op) bool {
		if (o.Kind == OpUpload || o.Kind == OpCreateFolder) && o.Local != nil && dbxpath.Lower(o.Local.Path) == k {
			if o.Replaces != "" && forget {
				forgets = append(forgets, Op{Kind: OpForget, FileID: o.Replaces, Synced: o.Synced})
			}
			return true
		}
		return false
	})
	p.ops = append(p.ops, forgets...)
}

// planLocalAdds handles local entries with no identity.
func (p *planner) planLocalAdds() {
	for _, k := range p.localKeys {
		l := p.in.Local[k]
		if _, claimed := p.claimedPath[k]; claimed || p.consumed[k] || l.Busy {
			continue
		}
		if id, taken := p.remoteByPath[k]; taken && !p.remoteDoomed[id] {
			// The server has another entry here (e.g. renamed into this
			// path): move the local one aside, it is uploaded next round.
			p.add(Op{Kind: OpMoveLocal, To: p.conflictName(l.Path), Local: l})
			continue
		}
		if l.IsDir {
			p.add(Op{Kind: OpCreateFolder, Local: l})
		} else {
			p.add(Op{Kind: OpUpload, Local: l})
		}
	}
}

// resolveMoveTargets makes room for local moves that follow the server.
// The local entry at a move's target may belong to another identity:
//   - being deleted: local deletes run first in the same round;
//   - moving away itself (a chain or a swap): this move parks at a
//     temporary sibling name and finishes next round, which also breaks
//     cycles;
//   - being re-created on the server after a remote delete: its path is
//     taken there, so it steps aside as a local rename instead and keeps
//     its Synced entry; the next round uploads it under the new name.
func (p *planner) resolveMoveTargets() {
	var stepAside []string
	for i := range p.ops {
		o := &p.ops[i]
		if o.Kind != OpMoveLocal || o.FileID == "" || o.Remote == nil || o.To != o.Remote.Path {
			continue
		}
		k := dbxpath.Lower(o.To)
		if k == dbxpath.Lower(o.Local.Path) {
			continue // case-only rename
		}
		if _, moving := p.movingOutL[k]; moving {
			o.To = p.siblingName(o.To, "移動中")
		} else if p.recreated[k] {
			stepAside = append(stepAside, k)
		}
	}
	for _, k := range stepAside {
		occ := p.in.Local[k]
		p.dropRecreate(k, false)
		p.add(Op{Kind: OpMoveLocal, To: p.conflictName(occ.Path), Local: occ})
	}
}

// conflictName returns a free sibling name for a conflict copy:
// "name (device 的衝突副本 2026-11-30).ext", then " 2", " 3"… (§6.4).
func (p *planner) conflictName(orig string) string {
	return p.siblingName(orig, fmt.Sprintf("%s 的衝突副本 %s", p.in.Device, p.in.Now.Format("2006-01-02")))
}

// siblingName returns a free name next to orig: "name (tag).ext", then
// "name (tag 2).ext"…, free locally, remotely and within this plan.
func (p *planner) siblingName(orig, tag string) string {
	dir, base := dbxpath.Parent(orig), path.Base(orig)
	ext := path.Ext(base)
	if ext == base { // ".bashrc" has no extension
		ext = ""
	}
	stem := strings.TrimSuffix(base, ext)
	for n := 1; ; n++ {
		label := tag
		if n > 1 {
			label = fmt.Sprintf("%s %d", tag, n)
		}
		name := fmt.Sprintf("%s (%s)%s", stem, label, ext)
		cand, err := dbxpath.Join(dir, name)
		if err != nil {
			// Too long: fall back to a short name.
			cand, _ = dbxpath.Join(dir, fmt.Sprintf("conflict-%d%s", n, ext))
		}
		k := dbxpath.Lower(cand)
		_, inLocal := p.in.Local[k]
		_, inRemote := p.remoteByPath[k]
		if !inLocal && !inRemote && !p.takenNames[k] {
			p.takenNames[k] = true
			return cand
		}
	}
}

// Schedule orders a plan for execution (design.md §7.8). If it contains
// moves, only local deletes, folder creations and the outermost moves
// run this round, so the next plan sees settled paths. Otherwise: deletes (deepest first),
// forgets, folder creations (shallowest first), then transfers.
func Schedule(ops []Op) (run []Op, movesOnly bool) {
	var moves []Op
	for _, o := range ops {
		if o.IsMove() {
			moves = append(moves, o)
		}
	}
	rank := func(o Op) int {
		switch o.Kind {
		case OpDeleteRemote, OpDeleteLocal:
			return 0
		case OpForget:
			return 1
		case OpMkdirLocal, OpCreateFolder:
			return 2
		case OpMoveLocal, OpMoveRemote:
			if o.FileID == "" {
				return 3 // local adds stepping aside free targets for moves
			}
			return 4
		}
		return 5
	}
	if len(moves) > 0 {
		movesOnly = true
		for _, o := range ops {
			switch {
			case o.Kind == OpDeleteLocal, o.Kind == OpForget,
				o.Kind == OpMkdirLocal, o.Kind == OpCreateFolder:
				// Local deletes may free a move's target (a folder that
				// still holds entries moving out just stays until the
				// next round); new folders may be a move's destination
				// parent. Server deletes wait: deleting a folder there
				// takes its whole subtree, which may still hold entries
				// this round moves out.
				run = append(run, o)
			}
		}
		for _, m := range moves {
			if !hasMovingAncestor(m, moves) {
				run = append(run, m)
			}
		}
	} else {
		run = append(run, ops...)
	}
	slices.SortStableFunc(run, func(a, b Op) int {
		if c := cmp.Compare(rank(a), rank(b)); c != 0 {
			return c
		}
		da, db := depth(a.Path()), depth(b.Path())
		if rank(a) == 0 {
			da, db = -da, -db // deletes: deepest first
		}
		return cmp.Or(cmp.Compare(da, db), cmp.Compare(dbxpath.Lower(a.Path()), dbxpath.Lower(b.Path())))
	})
	return run, movesOnly
}

// hasMovingAncestor reports whether a folder above m's source is being
// moved in the same direction; m then happens implicitly.
func hasMovingAncestor(m Op, moves []Op) bool {
	src := dbxpath.Lower(m.Path())
	for _, o := range moves {
		if o.Kind != m.Kind || o.FileID == m.FileID {
			continue
		}
		dir := dbxpath.Lower(o.Path())
		if src != dir && dbxpath.IsWithin(src, dir) {
			return true
		}
	}
	return false
}
