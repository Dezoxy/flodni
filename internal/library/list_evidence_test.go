package library

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListEvidence(t *testing.T) {
	m := listFixture(t, "tv", 2)
	m.cfg.FileState = func(string, int) FileFacts { t.Fatal("session scan"); return FileFacts{} }
	calls := 0
	m.cfg.ListEvidence = func(hash string, index int, size int64) ListEvidence {
		calls++
		if hash != fmt.Sprintf("%040x", 1) || index != calls || size != 2<<30 {
			t.Fatalf("wrong stub identity %s %d %d", hash, index, size)
		}
		return ListEvidence{Windows: "partial", Readability: "failed", ReadAge: "older"}
	}
	if _, err := m.List("tv"); err != nil || calls != 0 {
		t.Fatalf("internal listing enriched: %d %v", calls, err)
	}
	rec := httptest.NewRecorder()
	NewHandler(m).List(rec, httptest.NewRequest(http.MethodGet, "/api/library/list?type=tv", nil))
	var rows []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil || len(rows) != 2 || calls != 2 ||
		rows[0]["windows"] != "partial" || rows[1]["readability"] != "failed" || rows[1]["read_age"] != "older" {
		t.Fatalf("wire rows = %v, calls %d, err %v", rows, calls, err)
	}
}

func TestListEvidenceRejectsAmbiguousIdentity(t *testing.T) {
	dir := t.TempDir()
	m := New(Config{MoviesDir: dir, GoStormURL: "http://engine.invalid"})
	hash := strings.Repeat("a", 40)
	valid := m.streamURL(hash, 1)
	for i, body := range []string{
		"{}", "{bad", valid, valid + "\n0", valid + "\n-1",
		m.streamURL(hash, 0) + "\n99", m.streamURL(hash+"a", 1) + "\n99",
		valid + "&index=2\n99", valid + "&link=" + hash + "\n99", strings.Replace(valid, "index=1", "index=1x", 1) + "\n99",
	} {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("Title%d.mkv", i)), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m.cfg.ListEvidence = func(string, int, int64) ListEvidence { t.Fatal("ambiguous lookup"); return ListEvidence{} }
	rec := httptest.NewRecorder()
	NewHandler(m).List(rec, httptest.NewRequest(http.MethodGet, "/api/library/list", nil))
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "windows") {
		t.Fatalf("legacy response %d: %s", rec.Code, rec.Body.String())
	}
}

func TestListEvidenceBudget(t *testing.T) {
	m := New(Config{GoStormURL: "http://engine.invalid", ListEvidence: func(string, int, int64) ListEvidence {
		return ListEvidence{Readability: "present"}
	}})
	st := stub{Hash: strings.Repeat("a", 40), FileIndex: 2, Size: 99}
	url := m.streamURL(st.Hash, st.FileIndex)
	if m.listEvidence(st, url, 49999) == nil || m.listEvidence(st, url, 50000) != nil {
		t.Fatal("only the first 50,000 rows should have evidence")
	}
}
