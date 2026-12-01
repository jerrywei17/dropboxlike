package main

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/clientapi"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Account and devices (design.md §9.1).

func (a *app) account(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return usageError("account takes no arguments")
	}
	_, conn, err := clientapi.Connect(a.configDir)
	if err != nil {
		return err
	}
	defer conn.Close()
	acc, err := dbxv1.NewAccountServiceClient(conn).GetAccount(ctx, &dbxv1.GetAccountRequest{})
	if err != nil {
		return err
	}
	pct := 0.0
	if acc.GetQuotaBytes() > 0 {
		pct = 100 * float64(acc.GetUsedBytes()) / float64(acc.GetQuotaBytes())
	}
	fmt.Fprintf(a.stdout, "%s (user %d)\nused %s of %s (%.1f%%)\n", acc.GetEmail(), acc.GetUserId(),
		human(acc.GetUsedBytes()), human(acc.GetQuotaBytes()), pct)
	return nil
}

func (a *app) devices(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return usageError("devices takes no arguments")
	}
	_, conn, err := clientapi.Connect(a.configDir)
	if err != nil {
		return err
	}
	defer conn.Close()
	resp, err := dbxv1.NewAccountServiceClient(conn).ListDevices(ctx, &dbxv1.ListDevicesRequest{})
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "DEVICE_ID\tNAME\tPLATFORM\tLAST SEEN\tSTATUS")
	for _, d := range resp.GetDevices() {
		st := "active"
		if d.GetRevokedUnixMs() > 0 {
			st = "signed out " + msTime(d.GetRevokedUnixMs())
		}
		if d.GetCurrent() {
			st += " (this device)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", d.GetDeviceId(), d.GetName(), d.GetPlatform(), msTime(d.GetLastSeenUnixMs()), st)
	}
	return tw.Flush()
}

func (a *app) revokeDevice(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError("revoke-device: want DEVICE_ID (see `client devices`)")
	}
	cred, err := clientapi.LoadCredentials(a.configDir)
	if err != nil {
		return err
	}
	if strings.EqualFold(args[0], cred.DeviceID) {
		return fmt.Errorf("that is this device; use `client logout`")
	}
	_, conn, err := clientapi.Connect(a.configDir)
	if err != nil {
		return err
	}
	defer conn.Close()
	resp, err := dbxv1.NewAccountServiceClient(conn).RevokeDevice(ctx, &dbxv1.RevokeDeviceRequest{DeviceId: args[0]})
	if err != nil {
		return err
	}
	if resp.GetRevoked() {
		fmt.Fprintln(a.stdout, "device signed out; it stops syncing right away")
	} else {
		fmt.Fprintln(a.stdout, "device was already signed out")
	}
	return nil
}

// logout revokes this device on the server and forgets its credentials.
// The sync state stays: logging in again (a new device) resumes from it.
func (a *app) logout(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return usageError("logout takes no arguments")
	}
	cred, err := clientapi.LoadCredentials(a.configDir)
	if err != nil {
		return err
	}
	_, conn, err := clientapi.Connect(a.configDir)
	if err != nil {
		return err
	}
	_, err = dbxv1.NewAccountServiceClient(conn).RevokeDevice(ctx, &dbxv1.RevokeDeviceRequest{DeviceId: cred.DeviceID})
	conn.Close()
	if err != nil && status.Code(err) != codes.Unauthenticated {
		return fmt.Errorf("signing out on the server: %w", err)
	}
	if err := clientapi.DeleteCredentials(a.configDir); err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, "logged out")
	return nil
}

func msTime(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return time.UnixMilli(ms).Local().Format("2006-01-02 15:04")
}
