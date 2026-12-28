package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"flodni/internal/library"
)

func TestReplacementReviewStopsPrunesAndUnlink(t *testing.T) {
	b, db := pruneFileEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tv-replacement.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	prev := replacementRecovery
	t.Cleanup(func() { replacementRecovery = prev })
	replacementRecovery = library.RecoverReplacements(dir, t.TempDir(), db, nil)
	b.pruneReadability(true)
	b.pruneFileState(true)
	if rowCount(t, db) != 2 || fileStateRows(t, db) != 2 || pruneGuard(logger, "inode", true, 0, 3, nil) {
		t.Fatal("pruned during TV review")
	}
	if got := (&VirtualDirNode{}).Unlink(t.Context(), "episode.mkv"); got != syscall.EROFS {
		t.Fatalf("unlink = %v", got)
	}
	rec := httptest.NewRecorder()
	newNZBHandler(nil)(rec, httptest.NewRequest(http.MethodPost, "/api/library/nzb", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("NZB status = %d", rec.Code)
	}
}
