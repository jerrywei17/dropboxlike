// Command client is the desktop client. In M1 it is a one-shot CLI that
// pushes a folder to the server and downloads one; the sync daemon arrives
// in M2 (design.md §7).
//
//	client [--config-dir DIR] register --email E [--server HOST:PORT]
//	client [--config-dir DIR] login --email E [--server HOST:PORT] [--device-name N]
//	client [--config-dir DIR] whoami
//	client [--config-dir DIR] upload LOCAL_DIR [REMOTE_DIR]
//	client [--config-dir DIR] download REMOTE_DIR LOCAL_DIR
//	client [--config-dir DIR] ls [-r] [REMOTE_PATH]
//
// Passwords are read from DBX_PASSWORD or prompted for.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"dropboxlike/internal/clientapi"
	"dropboxlike/internal/transfer"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// version is set at build time with -ldflags "-X main.version=<sha>".
var version = "dev"

const usage = `usage: client [--config-dir DIR] <command> [args]

commands:
  register --email E [--server HOST:PORT] [--tls]
  login --email E [--server HOST:PORT] [--tls] [--device-name NAME]
  whoami
  upload LOCAL_DIR [REMOTE_DIR]       push a folder (default REMOTE_DIR: /)
  download REMOTE_DIR LOCAL_DIR       fetch a folder
  ls [-r] [REMOTE_PATH]
  version

The password is read from DBX_PASSWORD, or prompted for.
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
	case "whoami":
		return a.whoami(rest)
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
	fmt.Fprintf(a.stdout, "registered user %d; now run `client login --email %s`\n", resp.GetUserId(), *email)
	return nil
}

func (a *app) login(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	email := fs.String("email", "", "account email")
	host, _ := os.Hostname()
	device := fs.String("device-name", host, "name of this device, shown in conflict copies")
	server, useTLS := serverFlags(fs)
	if err := parse(fs, args); err != nil {
		return err
	}
	if *email == "" {
		return usageError("login: --email is required")
	}
	pw, err := a.password("Password: ")
	if err != nil {
		return err
	}
	conn, err := clientapi.Dial(*server, *useTLS, nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	resp, err := dbxv1.NewAuthServiceClient(conn).Login(ctx, &dbxv1.LoginRequest{
		Email: *email, Password: pw, DeviceName: *device, Platform: platform(),
	})
	if err != nil {
		return err
	}
	cred := &clientapi.Credentials{Server: *server, TLS: *useTLS}
	cred.FromToken(resp)
	if err := clientapi.SaveCredentials(a.configDir, cred); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "logged in as user %d, device %s\n", resp.GetUserId(), resp.GetDeviceId())
	return nil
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
	fmt.Fprintf(a.stdout, "user %d, device %s, root namespace %d, server %s\n", c.UserID, c.DeviceID, c.RootNSID, c.Server)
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
		HTTP:     transfer.NewHTTPClient(),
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
		HTTP:     transfer.NewHTTPClient(),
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
	sess, conn, err := clientapi.Connect(a.configDir)
	if err != nil {
		return err
	}
	defer conn.Close()
	stream, err := dbxv1.NewMetadataServiceClient(conn).ListFolder(ctx, &dbxv1.ListFolderRequest{
		NsId: sess.Credentials().RootNSID, Path: path, Recursive: *recursive,
	})
	if err != nil {
		return err
	}
	for {
		e, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if e.GetIsDir() {
			fmt.Fprintf(a.stdout, "%12s  %6s  %s/\n", "-", "-", e.GetPath())
		} else {
			fmt.Fprintf(a.stdout, "%12d  r%-5d  %s\n", e.GetSize(), e.GetRev(), e.GetPath())
		}
	}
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
