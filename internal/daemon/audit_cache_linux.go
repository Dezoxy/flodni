package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"flodni/internal/warmup"
)

func auditCacheMain(ctx context.Context, args []string, out, diagnostics io.Writer) int {
	if len(args) != 1 {
		_, _ = fmt.Fprintln(diagnostics, "usage: flodni audit-cache /absolute/path/to/offline/index")
		return 2
	}
	report := warmup.AuditCache(ctx, args[0])
	if err := json.NewEncoder(out).Encode(report); err != nil {
		_, _ = fmt.Fprintln(diagnostics, "audit-cache: cannot write report")
		return 2
	}
	if !report.Complete || report.Windows == 0 {
		return 2
	}
	if !report.Clean() {
		return 1
	}
	return 0
}
