package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"flodni/internal/usenet/retention"
)

func usenetCatalogMain(ctx context.Context, args []string, out, diagnostic io.Writer) int {
	flags := flag.NewFlagSet("usenet-catalog", flag.ContinueOnError)
	// The default parser includes raw values in errors. Keep diagnostics fixed.
	flags.SetOutput(io.Discard)
	var o retention.Options
	flags.StringVar(&o.Catalog, "catalog", "", "existing private manifest directory")
	flags.StringVar(&o.Library, "library", "", "protected library root")
	flags.StringVar(&o.Staging, "staging", "", "protected staging root")
	flags.StringVar(&o.Bridge, "bridge", "", "Bridge journal directory")
	flags.StringVar(&o.TargetPrefix, "target-prefix", "", "absolute Usenet virtual prefix")
	flags.Int64Var(&o.QuotaBytes, "quota-bytes", 0, "configured admission quota in bytes")
	flags.IntVar(&o.GraceDays, "grace-days", 14, "days of observed absence before quarantine (14..36500)")
	flags.StringVar(&o.Mode, "mode", "preview", "preview, apply, restore or rebind (operator only after a verified cold restore to new directories)")
	flags.BoolVar(&o.BackupVerified, "backup-verified", false, "confirm verified cold backups for mutations")
	flags.StringVar(&o.RestoreID, "restore-id", "", "one 64-digit lowercase hexadecimal release ID for restore")
	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		if _, err := fmt.Fprintln(out, "flodni usenet-catalog requires absolute paths and an offline stack under the host writer lock."); err != nil {
			return 1
		}
		flags.SetOutput(out)
		flags.PrintDefaults()
		return 0
	}
	if err != nil || flags.NArg() != 0 || !o.Valid() {
		_, _ = fmt.Fprintln(diagnostic, "Invalid catalog maintenance arguments. See usenet-catalog --help.")
		return 2
	}
	if path := os.Getenv(usenetArchiveKeyEnv); path != "" {
		o.LoadKey = func() ([]byte, error) {
			for _, root := range []string{o.Library, o.Staging, o.Bridge} {
				if !outsideUsenetSource(root, path) {
					return nil, errors.New("unsafe archive key location")
				}
			}
			return loadUsenetArchiveKey(o.Catalog, path)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	report, err := retention.Run(ctx, o)
	if json.NewEncoder(out).Encode(report) != nil || err != nil {
		_, _ = fmt.Fprintln(diagnostic, "Catalog maintenance failed. Verify the offline inputs and private state.")
		return 1
	}
	return 0
}
