// Command client is the desktop client: the sync daemon (design.md §7.8)
// plus the one-shot commands of M1.
//
//	client [--config-dir DIR] register --email E [--server HOST:PORT]
//	client [--config-dir DIR] login [--server HOST:PORT] [--notify URL] [--device-name N] [--password --email E]
//	client [--config-dir DIR] whoami
//	client [--config-dir DIR] sync [--once] LOCAL_DIR
//	client [--config-dir DIR] status
//	client [--config-dir DIR] approve-deletes | reject-deletes
//	client [--config-dir DIR] exclude REMOTE_DIR | include REMOTE_DIR | excluded
//	client [--config-dir DIR] history REMOTE_PATH | restore REMOTE_PATH REV
//	client [--config-dir DIR] trash [REMOTE_DIR] | undelete [--to PATH] REMOTE_PATH
//	client [--config-dir DIR] share REMOTE_DIR | shares | members SHARED_DIR
//	client [--config-dir DIR] invite [--role R] SHARED_DIR EMAIL | remove-member SHARED_DIR EMAIL
//	client [--config-dir DIR] leave SHARED_DIR | mount NS_ID [REMOTE_PATH] | unshare SHARED_DIR
//	client [--config-dir DIR] invites | accept NS_ID [REMOTE_PATH] | decline NS_ID
//	client [--config-dir DIR] limits [--up RATE] [--down RATE]
//	client [--config-dir DIR] account | devices | revoke-device DEVICE_ID | logout
//	client [--config-dir DIR] upload LOCAL_DIR [REMOTE_DIR]
//	client [--config-dir DIR] download REMOTE_DIR LOCAL_DIR
//	client [--config-dir DIR] ls [-r] [REMOTE_PATH]
//
// login approves the device in the browser (Device Authorization Grant,
// design.md §9.2); with --password, or DBX_PASSWORD set, it takes the
// password instead, read from DBX_PASSWORD or prompted for.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/localdb"
	"dropboxlike/internal/logging"
	"dropboxlike/internal/syncengine"
	"dropboxlike/internal/watcher"

	"dropboxlike/internal/clientapi"
	"dropboxlike/internal/transfer"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// version is set at build time with -ldflags "-X main.version=<sha>".
var version = "dev"

const usage = `usage: client [--config-dir DIR] <command> [args]

commands:
  register --email E [--server HOST:PORT] [--tls]
  login [--server HOST:PORT] [--tls] [--notify URL] [--device-name NAME]
        [--no-browser] [--token-store auto|keychain|file]
                                      approve this device in the web app
  login --password --email E [...]    log in with the password instead
  whoami
  account                             email, quota and usage
  devices                             list your devices
  revoke-device DEVICE_ID             sign another device out
  logout                              sign this device out
  sync [--once] LOCAL_DIR             keep LOCAL_DIR in sync with your files
                                      (--once: until settled, then exit)
  status                              sync state of this config directory
  limits [--up RATE] [--down RATE]    bandwidth limits of the sync daemon, e.g.
                                      5MB or 500KB per second; 0 = unlimited
  approve-deletes                     allow a paused mass delete
  reject-deletes                      keep a paused mass delete's entries on the
                                      server and download them back instead
  exclude REMOTE_DIR                  selective sync: keep a folder off this device
  include REMOTE_DIR                  sync an excluded folder again
  excluded                            list excluded folders
  history REMOTE_PATH                 list a file's revisions
  restore REMOTE_PATH REV             make an old revision current again
  trash [REMOTE_DIR]                  list deleted files and folders (30 days)
  undelete [--to PATH] REMOTE_PATH    bring a deleted file or folder back
  share REMOTE_DIR                    turn a folder into a shared folder
  shares                              list shared folders you belong to
  members SHARED_DIR                  list a shared folder's members
  invite [--role editor|viewer] SHARED_DIR EMAIL
                                      invite a member (or change their role)
  remove-member SHARED_DIR EMAIL      remove a member or withdraw an invitation
  invites                             invitations to shared folders
  accept NS_ID [REMOTE_PATH]          join a shared folder you were invited to
  decline NS_ID                       decline an invitation
  leave SHARED_DIR                    leave a shared folder
  mount NS_ID [REMOTE_PATH]           mount a shared folder again
  unshare SHARED_DIR                  stop sharing (owner): members are removed,
                                      the contents stay in your files
  upload LOCAL_DIR [REMOTE_DIR]       push a folder (default REMOTE_DIR: /)
  download REMOTE_DIR LOCAL_DIR       fetch a folder
  ls [-r] [REMOTE_PATH]
  version

Passwords are read from DBX_PASSWORD, or prompted for.
`

type usageError string

func (e usageError) Error() string { return string(e) }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		var u usageError
		if errors.As(err, &u) {
			fmt.Fprintf(os.Stderr, "client: %v\n\n%s", err, usage)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "client: %v\n", err)
		os.Exit(1)
	}
}

type app struct {
	configDir string
	stdin     io.Reader
	stdout    io.Writer
	stderr    io.Writer
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	global := flag.NewFlagSet("client", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	defDir, _ := os.UserConfigDir()
	configDir := global.String("config-dir", filepath.Join(defDir, "dropboxlike"), "client state directory")
	if err := global.Parse(args); err != nil {
		return usageError(err.Error())
	}
	if global.NArg() == 0 {
		return usageError("missing command")
	}
	a := &app{configDir: *configDir, stdin: stdin, stdout: stdout, stderr: stderr}
	cmd, rest := global.Arg(0), global.Args()[1:]
	switch cmd {
	case "register":
		return a.register(ctx, rest)
	case "login":
		return a.login(ctx, rest)
	case "account":
		return a.account(ctx, rest)
	case "devices":
		return a.devices(ctx, rest)
	case "revoke-device":
		return a.revokeDevice(ctx, rest)
	case "logout":
		return a.logout(ctx, rest)
	case "unshare":
		return a.unshare(ctx, rest)
	case "whoami":
		return a.whoami(rest)
	case "sync":
		return a.sync(ctx, rest)
	case "status":
		return a.status(ctx, rest)
	case "limits":
		return a.limits(rest)
	case "invites":
		return a.invites(ctx, rest)
	case "accept":
		return a.answerInvite(ctx, rest, true)
	case "decline":
		return a.answerInvite(ctx, rest, false)
	case "approve-deletes":
		return a.decideDeletes(rest, true)
	case "reject-deletes":
		return a.decideDeletes(rest, false)
	case "exclude":
		return a.exclude(rest, true)
	case "include":
		return a.exclude(rest, false)
	case "excluded":
		return a.listExcluded(rest)
	case "history":
		return a.history(ctx, rest)
	case "restore":
		return a.restore(ctx, rest)
	case "trash":
		return a.trash(ctx, rest)
	case "undelete":
		return a.undelete(ctx, rest)
	case "share":
		return a.share(ctx, rest)
	case "shares":
		return a.shares(ctx, rest)
	case "members":
		return a.members(ctx, rest)
	case "invite":
		return a.invite(ctx, rest)
	case "remove-member":
		return a.removeMember(ctx, rest, false)
	case "leave":
		return a.removeMember(ctx, rest, true)
	case "mount":
		return a.mount(ctx, rest)
	case "upload":
		return a.upload(ctx, rest)
	case "download":
		return a.download(ctx, rest)
	case "ls":
		return a.ls(ctx, rest)
	case "version":
		fmt.Fprintln(stdout, version)
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	}
	return usageError(fmt.Sprintf("unknown command %q", cmd))
}

func parse(fs *flag.FlagSet, args []string) error {
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return usageError(fmt.Sprintf("%s: %v", fs.Name(), err))
	}
	return nil
}

func (a *app) password(prompt string) (string, error) {
	if p := os.Getenv("DBX_PASSWORD"); p != "" {
		return p, nil
	}
	if f, ok := a.stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(a.stderr, prompt)
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(a.stderr)
		return string(b), err
	}
	line, err := bufio.NewReader(a.stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func serverFlags(fs *flag.FlagSet) (*string, *bool) {
	return fs.String("server", "localhost:8443", "gRPC address of the api server"),
		fs.Bool("tls", false, "use TLS (needed outside local development)")
}

func (a *app) register(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("register", flag.ContinueOnError)
	email := fs.String("email", "", "account email")
	server, useTLS := serverFlags(fs)
	if err := parse(fs, args); err != nil {
		return err
	}
	if *email == "" {
		return usageError("register: --email is required")
	}
	pw, err := a.password("New password: ")
	if err != nil {
		return err
	}
	conn, err := clientapi.Dial(*server, *useTLS, nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	resp, err := dbxv1.NewAuthServiceClient(conn).Register(ctx, &dbxv1.RegisterRequest{Email: *email, Password: pw})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "registered user %d; now run `client login` (or `client login --password --email %s`)\n", resp.GetUserId(), *email)
	return nil
}

func (a *app) login(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	usePassword := fs.Bool("password", false, "log in with email and password instead of approving in the browser")
	email := fs.String("email", "", "account email (with --password)")
	host, _ := os.Hostname()
	device := fs.String("device-name", host, "name of this device, shown in conflict copies")
	server, useTLS := serverFlags(fs)
	notifyURL := fs.String("notify", "", "notify service URL (default: ws[s]://SERVER_HOST:8081)")
	noBrowser := fs.Bool("no-browser", false, "only print the approval link")
	tokenStore := fs.String("token-store", "auto", "where the tokens are kept: auto (the OS keychain if there is one), keychain or file")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *notifyURL == "" {
		*notifyURL = defaultNotifyURL(*server, *useTLS)
	}
	if os.Getenv("DBX_PASSWORD") != "" {
		*usePassword = true
	}
	if *usePassword && *email == "" {
		return usageError("login: --email is required with --password")
	}
	switch *tokenStore {
	case "auto", clientapi.TokenStoreKeychain, clientapi.TokenStoreFile:
	default:
		return usageError("login: --token-store must be auto, keychain or file")
	}
	conn, err := clientapi.Dial(*server, *useTLS, nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	authc := dbxv1.NewAuthServiceClient(conn)
	var resp *dbxv1.TokenResponse
	if *usePassword {
		pw, err := a.password("Password: ")
		if err != nil {
			return err
		}
		resp, err = authc.Login(ctx, &dbxv1.LoginRequest{
			Email: *email, Password: pw, DeviceName: *device, Platform: platform(),
		})
		if err != nil {
			return err
		}
	} else if resp, err = a.deviceLogin(ctx, authc, *device, !*noBrowser); err != nil {
		return err
	}
	// A device from an earlier login of this config directory is replaced;
	// forget its keychain entry too.
	_ = clientapi.DeleteCredentials(a.configDir)
	cred := &clientapi.Credentials{Server: *server, TLS: *useTLS, NotifyURL: *notifyURL, DeviceName: *device}
	cred.FromToken(resp)
	store, err := clientapi.SaveNewCredentials(a.configDir, cred, *tokenStore)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "logged in as user %d, device %s\n", resp.GetUserId(), resp.GetDeviceId())
	if store == clientapi.TokenStoreFile && *tokenStore == "auto" {
		fmt.Fprintf(a.stderr, "no OS keychain available: the token is kept in %s (readable only by you)\n",
			filepath.Join(a.configDir, "credentials.json"))
	}
	return nil
}

// deviceLogin runs the Device Authorization Grant (design.md §9.2): the
// user approves this device in the web app; no password is typed here.
func (a *app) deviceLogin(ctx context.Context, authc dbxv1.AuthServiceClient, device string, browser bool) (*dbxv1.TokenResponse, error) {
	start, err := authc.StartDeviceAuth(ctx, &dbxv1.StartDeviceAuthRequest{DeviceName: device, Platform: platform()})
	if err != nil {
		return nil, err
	}
	link := start.GetVerificationUriComplete()
	if strings.HasPrefix(link, "http://") || strings.HasPrefix(link, "https://") {
		fmt.Fprintf(a.stdout, "To log in, open %s\nand check that it shows the code %s.\n", link, start.GetUserCode())
		if browser {
			_ = openBrowser(link)
		}
	} else {
		fmt.Fprintf(a.stdout, "To log in, open %s in the web app and enter the code %s.\n", start.GetVerificationUri(), start.GetUserCode())
	}
	fmt.Fprintf(a.stdout, "Waiting for approval (the code expires in %d minutes)...\n", start.GetExpiresIn()/60)

	interval := time.Duration(max(start.GetInterval(), 1)) * time.Second
	deadline := time.Now().Add(time.Duration(start.GetExpiresIn()) * time.Second)
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
		r, err := authc.PollDeviceAuth(ctx, &dbxv1.PollDeviceAuthRequest{DeviceCode: start.GetDeviceCode()})
		switch status.Code(err) {
		case codes.OK:
		case codes.PermissionDenied:
			return nil, errors.New("the login was denied in the web app")
		case codes.NotFound:
			return nil, errors.New("the code expired; run `client login` again")
		case codes.Unavailable:
			if time.Now().After(deadline) {
				return nil, err
			}
			continue // the server is restarting; keep waiting
		default:
			return nil, err
		}
		switch r.GetStatus() {
		case dbxv1.PollDeviceAuthResponse_APPROVED:
			return r.GetToken(), nil
		case dbxv1.PollDeviceAuthResponse_SLOW_DOWN:
			interval += 5 * time.Second
		}
		if time.Now().After(deadline) {
			return nil, errors.New("the code expired; run `client login` again")
		}
	}
}

// openBrowser opens url in the user's browser, if it can.
func openBrowser(url string) error {
	var cmds [][]string
	switch runtime.GOOS {
	case "darwin":
		cmds = [][]string{{"open", url}}
	case "windows":
		cmds = [][]string{{"rundll32", "url.dll,FileProtocolHandler", url}}
	default:
		cmds = [][]string{{"xdg-open", url}, {"wslview", url}}
	}
	var err error
	for _, c := range cmds {
		if err = exec.Command(c[0], c[1:]...).Start(); err == nil {
			return nil
		}
	}
	return err
}

// defaultNotifyURL assumes the notify role on port 8081 of the API host,
// as in local development (design.md §12.3).
func defaultNotifyURL(server string, useTLS bool) string {
	host, _, err := net.SplitHostPort(server)
	if err != nil {
		host = server
	}
	scheme := "ws"
	if useTLS {
		scheme = "wss"
	}
	return scheme + "://" + net.JoinHostPort(host, "8081")
}

func platform() string {
	switch runtime.GOOS {
	case "darwin":
		return "macos"
	case "windows":
		return "windows"
	default:
		return "linux"
	}
}

func (a *app) whoami(args []string) error {
	if len(args) != 0 {
		return usageError("whoami takes no arguments")
	}
	c, err := clientapi.LoadCredentials(a.configDir)
	if err != nil {
		return err
	}
	store := c.TokenStore
	if store == "" {
		store = clientapi.TokenStoreFile
	}
	fmt.Fprintf(a.stdout, "user %d, device %s, root namespace %d, server %s, token in %s\n", c.UserID, c.DeviceID, c.RootNSID, c.Server, store)
	return nil
}

func (a *app) upload(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("upload", flag.ContinueOnError)
	par := fs.Int("parallel", transfer.DefaultUploadParallel, "concurrent block uploads")
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return usageError("upload: want LOCAL_DIR [REMOTE_DIR]")
	}
	local, remote := fs.Arg(0), "/"
	if fs.NArg() == 2 {
		remote = fs.Arg(1)
	}
	if info, err := os.Stat(local); err != nil {
		return err
	} else if !info.IsDir() {
		return fmt.Errorf("%s is not a folder", local)
	}
	sess, conn, err := clientapi.Connect(a.configDir)
	if err != nil {
		return err
	}
	defer conn.Close()
	u := &transfer.Uploader{
		Meta:     dbxv1.NewMetadataServiceClient(conn),
		HTTP:     a.oneShotHTTP(),
		NS:       sess.Credentials().RootNSID,
		Parallel: *par,
		Stats:    &transfer.Stats{},
	}
	start := time.Now()
	stopProgress := a.progress(u.Stats, "hashed", true)
	err = u.UploadTree(ctx, local, remote)
	stopProgress()
	a.report(u.Stats, start, "uploaded", "sent")
	fmt.Fprintf(a.stdout, "  blocks already on server: %d\n", u.Stats.DedupBlocks.Load())
	return err
}

func (a *app) download(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("download", flag.ContinueOnError)
	par := fs.Int("parallel", transfer.DefaultDownloadParallel, "concurrent block downloads")
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return usageError("download: want REMOTE_DIR LOCAL_DIR")
	}
	sess, conn, err := clientapi.Connect(a.configDir)
	if err != nil {
		return err
	}
	defer conn.Close()
	d := &transfer.Downloader{
		Meta:     dbxv1.NewMetadataServiceClient(conn),
		Blocks:   dbxv1.NewBlockServiceClient(conn),
		HTTP:     a.oneShotHTTP(),
		NS:       sess.Credentials().RootNSID,
		Parallel: *par,
		Stats:    &transfer.Stats{},
	}
	start := time.Now()
	stopProgress := a.progress(d.Stats, "", false)
	err = d.DownloadTree(ctx, fs.Arg(0), fs.Arg(1))
	stopProgress()
	a.report(d.Stats, start, "downloaded", "received")
	return err
}

func (a *app) progress(s *transfer.Stats, hashedLabel string, showHashed bool) func() {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				line := fmt.Sprintf("  %d files, %s transferred", s.Files.Load(), human(s.Bytes.Load()))
				if showHashed {
					line += fmt.Sprintf(", %s %s", human(s.HashedBytes.Load()), hashedLabel)
				}
				fmt.Fprintln(a.stderr, line)
			}
		}
	}()
	return func() { close(done); <-finished }
}

func (a *app) report(s *transfer.Stats, start time.Time, verb, bytesVerb string) {
	el := time.Since(start).Round(time.Millisecond)
	fmt.Fprintf(a.stdout, "%s %d files, created %d folders, %d unchanged; %s %s in %v (%s/s)\n",
		verb, s.Files.Load(), s.Folders.Load(), s.Unchanged.Load(), bytesVerb, human(s.Bytes.Load()), el,
		human(int64(float64(s.Bytes.Load())/max(el.Seconds(), 0.001))))
	for _, p := range s.Problems() {
		fmt.Fprintf(a.stderr, "  problem: %s\n", p)
	}
}

func (a *app) ls(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	recursive := fs.Bool("r", false, "list recursively")
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return usageError("ls: want at most one REMOTE_PATH")
	}
	path := "/"
	if fs.NArg() == 1 {
		path = fs.Arg(0)
	}
	s, ns, inner, err := a.resolveRemote(ctx, path)
	if err != nil {
		return err
	}
	defer s.Close()
	return a.lsNamespace(ctx, s, ns, inner, *recursive)
}

// lsNamespace lists a folder of a namespace; with recursive, the shared
// folders mounted in it are listed too.
func (a *app) lsNamespace(ctx context.Context, s *server, ns int64, path string, recursive bool) error {
	stream, err := s.meta.ListFolder(ctx, &dbxv1.ListFolderRequest{NsId: ns, Path: path, Recursive: recursive})
	if err != nil {
		return err
	}
	var mounts []int64
	for {
		e, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		p := s.table.outer(ns, e.GetPath())
		switch {
		case e.GetMountNsId() != 0:
			fmt.Fprintf(a.stdout, "%12s  %6s  %s/  (shared folder, namespace %d)\n", "-", "-", p, e.GetMountNsId())
			mounts = append(mounts, e.GetMountNsId())
		case e.GetIsDir():
			fmt.Fprintf(a.stdout, "%12s  %6s  %s/\n", "-", "-", p)
		default:
			fmt.Fprintf(a.stdout, "%12d  r%-5d  %s\n", e.GetSize(), e.GetRev(), p)
		}
	}
	if recursive {
		for _, m := range mounts {
			if err := a.lsNamespace(ctx, s, m, "/", true); err != nil {
				return err
			}
		}
	}
	return nil
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func (a *app) stateDB() (*localdb.DB, error) {
	if err := os.MkdirAll(a.configDir, 0o700); err != nil {
		return nil, err
	}
	return localdb.Open(filepath.Join(a.configDir, "state.db"))
}

// sync runs the sync daemon in the foreground (design.md §7.8).
func (a *app) sync(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	once := fs.Bool("once", false, "sync until settled, then exit")
	logLevel := fs.String("log-level", "info", "debug, info, warn or error")
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageError("sync: want LOCAL_DIR")
	}
	root, err := filepath.Abs(fs.Arg(0))
	if err != nil {
		return err
	}
	if info, err := os.Stat(root); err != nil {
		return err
	} else if !info.IsDir() {
		return fmt.Errorf("%s is not a folder", root)
	}
	log, err := logging.New(a.stderr, "text", *logLevel)
	if err != nil {
		return usageError(err.Error())
	}
	sess, conn, err := clientapi.Connect(a.configDir)
	if err != nil {
		return err
	}
	defer conn.Close()
	db, err := a.stateDB()
	if err != nil {
		return err
	}
	defer db.Close()
	cred := sess.Credentials()
	device := cred.DeviceName
	if device == "" {
		device, _ = os.Hostname()
	}
	limits := transfer.NewLimits()
	applyLimits(db, limits, log)
	syncer := &syncengine.Syncer{
		Root: root, ConfigDir: a.configDir, DB: db,
		Meta: dbxv1.NewMetadataServiceClient(conn), Blocks: dbxv1.NewBlockServiceClient(conn),
		Sharing: dbxv1.NewSharingServiceClient(conn),
		HTTP:    transfer.NewLimitedHTTPClient(limits), NS: cred.RootNSID, Device: device, Log: log,
	}
	if err := syncer.Prepare(); err != nil {
		return err
	}
	defer syncer.Close()
	a.mentionInvites(ctx, conn)

	if *once {
		for round := 0; round < 100; round++ {
			res, err := syncer.Cycle(ctx)
			if err != nil {
				return err
			}
			a.reportRound(res)
			if res.Settled() {
				fmt.Fprintln(a.stdout, "up to date")
				return nil
			}
			if res.Done == 0 && !res.Busy {
				return errors.New("sync did not settle; see the log above")
			}
			if res.Busy {
				time.Sleep(time.Second)
			}
		}
		return errors.New("sync did not settle after 100 rounds")
	}

	wake := syncengine.NewWaker()
	w, err := watcher.New(root, log)
	if err != nil {
		return fmt.Errorf("watch %s: %w", root, err)
	}
	defer w.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = w.Run(ctx, wake.Wake) }()
	go syncengine.FollowNotifications(ctx, sess, syncer.Cursors, wake, log)
	go syncengine.WatchControl(ctx, db, wake)
	go func() { // `client limits` takes effect within seconds
		t := time.NewTicker(syncengine.ControlPoll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				applyLimits(db, limits, log)
			}
		}
	}()

	fmt.Fprintf(a.stdout, "syncing %s (Ctrl-C to stop)\n", root)
	idle := false
	return syncer.Run(ctx, wake, func(res syncengine.Result, err error) {
		if err != nil {
			return
		}
		a.reportRound(res)
		if res.Settled() && !idle {
			log.Info("up to date")
		}
		idle = res.Settled()
	})
}

func (a *app) reportRound(res syncengine.Result) {
	if res.DeletesPaused > 0 {
		fmt.Fprintf(a.stderr, "  %d deletes paused (mass-delete protection); see `client status`, then run `client approve-deletes` or `client reject-deletes`\n", res.DeletesPaused)
	}
	if res.Skipped > 0 {
		fmt.Fprintf(a.stderr, "  %d local entries cannot be synced (symlinks, special files, invalid or case-clashing names)\n", res.Skipped)
	}
}

func (a *app) status(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return usageError("status takes no arguments")
	}
	db, err := a.stateDB()
	if err != nil {
		return err
	}
	defer db.Close()
	st, err := syncengine.Status(db)
	if err != nil {
		return err
	}
	if st[localdb.KeySyncRoot] == "" {
		fmt.Fprintln(a.stdout, "not syncing yet: run `client sync LOCAL_DIR`")
		return nil
	}
	fmt.Fprintf(a.stdout, "sync root:      %s\nnamespace:      %s\ncursor:         %s\nsynced entries: %s\n",
		st[localdb.KeySyncRoot], st[localdb.KeyNS], st[localdb.KeyCursor], st["synced_entries"])
	if up, down := readLimits(db); up > 0 || down > 0 {
		fmt.Fprintf(a.stdout, "bandwidth:      up %s, down %s\n", rateText(up), rateText(down))
	}
	a.printStatusDetails(st)
	if _, conn, err := clientapi.Connect(a.configDir); err == nil {
		a.mentionInvites(ctx, conn)
		conn.Close()
	}
	mounts, err := a.mountDBs(db)
	if err != nil {
		return err
	}
	defer closeMounts(mounts)
	for _, m := range mounts {
		st, err := syncengine.Status(m.db)
		if err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "\nshared folder:  %s (namespace %d)\ncursor:         %s\nsynced entries: %s\n",
			m.path, m.ns, st[localdb.KeyCursor], st["synced_entries"])
		a.printStatusDetails(st)
	}
	return nil
}

func (a *app) printStatusDetails(st map[string]string) {
	if n := st["excluded"]; n != "0" {
		fmt.Fprintf(a.stdout, "excluded:       %s folders (see `client excluded`)\n", n)
	}
	if p := st[localdb.KeyPendingDeletes]; p != "" {
		fmt.Fprintf(a.stdout, "paused deletes: %s entries would be deleted on the server, for example:\n", p)
		for _, path := range pendingPaths(st[localdb.KeyPendingDeletePaths]) {
			fmt.Fprintf(a.stdout, "  %s\n", path)
		}
		switch {
		case st[localdb.KeyApprovedDeletes] != "":
			fmt.Fprintln(a.stdout, "approved; applied on the next round")
		case st[localdb.KeyRejectedDeletes] != "":
			fmt.Fprintln(a.stdout, "rejected; the entries are downloaded back on the next round")
		default:
			fmt.Fprintln(a.stdout, "run `client approve-deletes` to delete them, or `client reject-deletes` to keep them")
		}
	}
}
