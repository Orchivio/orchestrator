package catalog

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

func newTestLoader(t *testing.T, url string) *Loader {
	t.Helper()
	l, err := NewLoader(url, http.DefaultClient, time.Hour, func() time.Time { return fixedNow },
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestLoaderStartsEmbedded(t *testing.T) {
	l := newTestLoader(t, "https://example.com/c.yaml")
	if got := l.Current().Source; got != SourceEmbedded {
		t.Fatalf("source = %q", got)
	}
	if _, ok := l.Lookup("base"); !ok {
		t.Fatal("embedded base missing")
	}
}

func TestLoaderReplacesOnValid(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(validYAML)) }))
	defer srv.Close()
	l := newTestLoader(t, srv.URL)
	if err := l.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := l.Current()
	if s.Source != SourceURL || !s.LoadedAt.Equal(fixedNow) {
		t.Fatalf("snapshot = %+v", s)
	}
	if _, ok := l.Lookup("java21-maven3"); !ok {
		t.Fatal("entry missing")
	}
}

func TestLoaderKeepsLastGoodOnInvalid(t *testing.T) {
	var bad atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if bad.Load() {
			_, _ = w.Write([]byte("version: 9\n"))
			return
		}
		_, _ = w.Write([]byte(validYAML))
	}))
	defer srv.Close()
	l := newTestLoader(t, srv.URL)
	if err := l.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := l.Current()
	bad.Store(true)
	if err := l.Refresh(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	if l.Current().LoadedAt != before.LoadedAt || len(l.Current().Catalog.Entries) != 2 {
		t.Fatal("snapshot changed")
	}
}

func TestLoaderKeepsLastGoodOnNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
	defer srv.Close()
	l := newTestLoader(t, srv.URL)
	if err := l.Refresh(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	if l.Current().Source != SourceEmbedded {
		t.Fatal("snapshot changed")
	}
}

func TestLoaderKeepsLastGoodOnUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	url := srv.URL
	srv.Close()
	l := newTestLoader(t, url)
	if err := l.Refresh(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	if l.Current().Source != SourceEmbedded {
		t.Fatal("snapshot changed")
	}
}

func TestNewLoaderRejectsPlainHTTP(t *testing.T) {
	if _, err := NewLoader("http://example.com/c.yaml", nil, time.Hour, time.Now, slog.Default()); err == nil {
		t.Fatal("expected error")
	}
	if _, err := NewLoader("https://example.com/c.yaml", nil, 0, time.Now, slog.Default()); err == nil {
		t.Fatal("expected error for refresh <= 0")
	}
}

func TestLoaderRejectsRedirectToPlainHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/c.yaml" {
			http.Redirect(w, r, "http://example.com/c.yaml", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(validYAML))
	}))
	defer srv.Close()
	l := newTestLoader(t, srv.URL+"/c.yaml?token=secret")
	err := l.Refresh(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("query leaked: %v", err)
	}
	if l.Current().Source != SourceEmbedded {
		t.Fatal("snapshot changed")
	}
}

func TestLoaderFollowsLoopbackRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(validYAML))
	}))
	defer srv.Close()
	l := newTestLoader(t, srv.URL+"/old")
	if err := l.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestLoaderRefreshGivesUpOnHungResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done() // body never finishes
	}))
	t.Cleanup(srv.Close)
	l := newTestLoader(t, srv.URL)
	l.fetchTimeout = 50 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- l.Refresh(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Refresh still blocked after 5s")
	}
}
