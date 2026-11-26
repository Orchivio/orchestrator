package catalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"
)

const maxBodyBytes = 1 << 20 // 1 MiB

// Loader fetches the catalog from a URL periodically and keeps the last good
// snapshot; it starts with the embedded catalog.
type Loader struct {
	url     string
	logURL  string // url without query/fragment, safe to log
	client  *http.Client
	refresh time.Duration
	now     func() time.Time
	log     *slog.Logger
	current atomic.Pointer[Snapshot]
}

// NewLoader requires https (plain http only for loopback) and refresh > 0.
func NewLoader(rawURL string, client *http.Client, refresh time.Duration, now func() time.Time, log *slog.Logger) (*Loader, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("catalog url: unparsable")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return nil, errors.New("catalog url must be https (http only for loopback)")
	}
	if refresh <= 0 {
		return nil, errors.New("catalog refresh interval must be > 0")
	}
	if client == nil {
		client = http.DefaultClient
	}
	boot, err := Parse(embedded)
	if err != nil {
		return nil, fmt.Errorf("embedded catalog: %w", err)
	}
	l := &Loader{url: rawURL, logURL: u.Scheme + "://" + u.Host + u.Path, client: client, refresh: refresh, now: now, log: log}
	l.current.Store(&Snapshot{Catalog: boot, Source: SourceEmbedded})
	return l, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Refresh fetches and validates the catalog; on any error the current
// snapshot stays unchanged.
func (l *Loader) Refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.url, nil)
	if err != nil {
		return errors.New("catalog fetch: bad request")
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return fmt.Errorf("catalog fetch %s: %w", l.logURL, errors.Unwrap(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("catalog fetch %s: status %d", l.logURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("catalog read %s: %w", l.logURL, err)
	}
	if len(body) > maxBodyBytes {
		return fmt.Errorf("catalog fetch %s: body exceeds %d bytes", l.logURL, maxBodyBytes)
	}
	c, err := Parse(body)
	if err != nil {
		return err
	}
	l.current.Store(&Snapshot{Catalog: c, Source: SourceURL, LoadedAt: l.now()})
	return nil
}

// Run refreshes immediately, then every refresh interval until ctx is done.
func (l *Loader) Run(ctx context.Context) {
	ticker := time.NewTicker(l.refresh)
	defer ticker.Stop()
	for {
		if err := l.Refresh(ctx); err != nil {
			l.log.Warn("catalog refresh failed, keeping last snapshot", "url", l.logURL, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Current returns the snapshot in use.
func (l *Loader) Current() Snapshot { return *l.current.Load() }

// Lookup finds an entry in the current snapshot.
func (l *Loader) Lookup(id string) (Entry, bool) { return l.Current().Catalog.Lookup(id) }
