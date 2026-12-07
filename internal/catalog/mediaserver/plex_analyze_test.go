package mediaserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPlexAnalyzerListsTypedLeavesAndAnalyzesItem(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-Plex-Token") != plexSecret || strings.Contains(r.URL.RawQuery, plexSecret) {
			t.Error("Plex credential was not confined to the header")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /proxy/identity":
			_, _ = fmt.Fprint(w, `<MediaContainer machineIdentifier="test-plex" />`)
		case "GET /proxy/library/sections/2/all":
			if r.URL.Query().Get("type") != "4" || r.URL.Query().Get("X-Plex-Container-Start") != "3" || r.URL.Query().Get("X-Plex-Container-Size") != "2" {
				t.Errorf("unexpected paging query %v", r.URL.Query())
			}
			_, _ = fmt.Fprint(w, `<MediaContainer offset="3" size="1" totalSize="4"><Video ratingKey="42" type="episode"><Media><Part file="/plex/show.mkv"/></Media></Video></MediaContainer>`)
		case "GET /proxy/library/metadata/42":
			_, _ = fmt.Fprint(w, `<MediaContainer size="1" librarySectionID="2"><Video ratingKey="42" type="episode"><Media><Part file="/plex/show.mkv"/></Media></Video></MediaContainer>`)
		case "PUT /proxy/library/metadata/42/analyze":
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client, err := NewPlexAnalyzer(srv.URL+"/proxy/", plexSecret)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if id, err := client.Identity(ctx); id != "test-plex" || err != nil {
		t.Fatalf("identity = %q, %v", id, err)
	}
	items, more, err := client.ListLeaves(ctx, 2, PlexEpisode, 3, 2)
	if err != nil || more || len(items) != 1 || items[0].RatingKey != 42 || items[0].Media[0].Parts[0].File != "/plex/show.mkv" {
		t.Fatalf("page = %+v more=%v err=%v", items, more, err)
	}
	item, err := client.GetLeaf(ctx, 42)
	if err != nil || item.RatingKey != 42 || item.SectionID != 2 {
		t.Fatalf("item = %+v err=%v", item, err)
	}
	if err := client.Analyze(ctx, 42); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("requests = %d, want 4", got)
	}
}

func TestPlexAnalyzerRefusesRedirectAndSanitizesError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Use the original host too: redirects may change routes or methods there.
		if r.URL.Path == "/destination" {
			t.Error("followed redirect")
		}
		http.Redirect(w, r, "/destination?token="+plexSecret, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	client, err := NewPlexAnalyzer(srv.URL, plexSecret)
	if err != nil {
		t.Fatal(err)
	}
	err = client.Analyze(context.Background(), 42)
	if PlexStatus(err) != http.StatusTemporaryRedirect || strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), plexSecret) {
		t.Fatalf("unsafe redirect result %v", err)
	}
}

func TestPlexAnalyzerRejectsWrongOffset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `<MediaContainer offset="0" size="1" totalSize="10"><Video ratingKey="42" type="movie" /></MediaContainer>`)
	}))
	defer srv.Close()
	client, err := NewPlexAnalyzer(srv.URL, plexSecret)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.ListLeaves(context.Background(), 2, PlexMovie, 3, 2); err == nil {
		t.Fatal("mismatched page offset was accepted")
	}
}
