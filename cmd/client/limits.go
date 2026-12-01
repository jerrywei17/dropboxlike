package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"

	"dropboxlike/internal/localdb"
	"dropboxlike/internal/transfer"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Bandwidth limits (design.md §7.6) live in the root state database; the
// running daemon reads them every few seconds.

// parseRate reads "5MB", "500kb", "1.5M", "2048" (bytes) per second; "0"
// is unlimited. K, M and G are powers of 1024.
func parseRate(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	t = strings.TrimSuffix(t, "/S")
	t = strings.TrimSuffix(t, "B")
	mult := 1.0
	switch {
	case strings.HasSuffix(t, "K"):
		mult, t = 1<<10, t[:len(t)-1]
	case strings.HasSuffix(t, "M"):
		mult, t = 1<<20, t[:len(t)-1]
	case strings.HasSuffix(t, "G"):
		mult, t = 1<<30, t[:len(t)-1]
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("invalid rate %q: want e.g. 5MB, 500KB or 0", s)
	}
	n := int64(f * mult)
	if n > 0 && n < 1<<10 {
		return 0, fmt.Errorf("rate %q is below 1KB per second", s)
	}
	return n, nil
}

func rateText(n int64) string {
	if n <= 0 {
		return "unlimited"
	}
	return human(n) + "/s"
}

func readLimits(db *localdb.DB) (up, down int64) {
	up, _, _ = db.GetInt(localdb.KeyUpLimit)
	down, _, _ = db.GetInt(localdb.KeyDownLimit)
	return up, down
}

// applyLimits sets l from the state database, logging changes.
func applyLimits(db *localdb.DB, l *transfer.Limits, log *slog.Logger) {
	up, down := readLimits(db)
	if oldUp, oldDown := l.Get(); oldUp != up || oldDown != down {
		l.Set(up, down)
		log.Info("bandwidth limits", "up", rateText(up), "down", rateText(down))
	}
}

func (a *app) limits(args []string) error {
	fs := flag.NewFlagSet("limits", flag.ContinueOnError)
	up := fs.String("up", "", "upload limit per second, e.g. 5MB; 0 = unlimited")
	down := fs.String("down", "", "download limit per second, e.g. 20MB; 0 = unlimited")
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return usageError("limits: want [--up RATE] [--down RATE]")
	}
	db, err := a.stateDB()
	if err != nil {
		return err
	}
	defer db.Close()
	for _, s := range []struct{ flag, key string }{{*up, localdb.KeyUpLimit}, {*down, localdb.KeyDownLimit}} {
		if s.flag == "" {
			continue
		}
		n, err := parseRate(s.flag)
		if err != nil {
			return usageError("limits: " + err.Error())
		}
		v := ""
		if n > 0 {
			v = strconv.FormatInt(n, 10)
		}
		if err := db.SetControl(s.key, v); err != nil {
			return err
		}
	}
	u, d := readLimits(db)
	fmt.Fprintf(a.stdout, "upload:   %s\ndownload: %s\n", rateText(u), rateText(d))
	return nil
}

// oneShotHTTP is the block transfer client of upload and download: the
// daemon's limits apply to them too.
func (a *app) oneShotHTTP() *http.Client {
	p := filepath.Join(a.configDir, "state.db")
	if _, err := os.Stat(p); err != nil {
		return transfer.NewHTTPClient()
	}
	db, err := localdb.Open(p)
	if err != nil {
		return transfer.NewHTTPClient()
	}
	defer db.Close()
	l := transfer.NewLimits()
	l.Set(readLimits(db))
	return transfer.NewLimitedHTTPClient(l)
}

// mentionInvites points at unanswered invitations, if the server is
// reachable; it never fails the command.
func (a *app) mentionInvites(ctx context.Context, conn *grpc.ClientConn) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := dbxv1.NewSharingServiceClient(conn).ListInvites(ctx, &dbxv1.ListInvitesRequest{})
	if err != nil || len(resp.GetInvites()) == 0 {
		return
	}
	fmt.Fprintf(a.stdout, "invitations:    %d shared folder(s) waiting; see `client invites`\n", len(resp.GetInvites()))
}
