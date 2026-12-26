package adapters

import (
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	"github.com/orchivio/orchestrator/internal/config"
)

const (
	initialBackoff = time.Second
	maxBackoff     = 30 * time.Second
	// slowPollSeconds is the poll interval asked for while webhooks arrive;
	// webhookFresh is how long one delivery counts as "arriving".
	slowPollSeconds = 300
	webhookFresh    = 15 * time.Minute
)

// Run reads the tracker event stream of every tenant with projects and an
// active tracker connection and hands each event to handle. It follows config
// changes: a tenant's stream is (re)started when its project keys or its
// tracker credential change and stopped when it has no keys or credential left.
// Each stream reconnects with backoff. Run returns on ctx done once all
// streams have stopped.
func Run(ctx context.Context, cfg *config.Sync, reg *Registry,
	handle func(ctx context.Context, tenant string, ev *pluginv1.TrackerEvent) error, log *slog.Logger) {
	run(ctx, cfg, reg, handle, log, initialBackoff, maxBackoff)
}

// streamKey identifies what a running stream was started with; the
// credential only as its hash.
type streamKey struct {
	keys []string
	cred [sha256.Size]byte
	poll uint32 // poll_interval_seconds, 0 = adapter default
}

func (k streamKey) equal(o streamKey) bool {
	return k.cred == o.cred && k.poll == o.poll && slices.Equal(k.keys, o.keys)
}

// pollInterval is slowPollSeconds when every connection of a stream received
// a webhook within webhookFresh, else 0 (adapter default).
func pollInterval(now time.Time, received ...time.Time) uint32 {
	if len(received) == 0 {
		return 0
	}
	for _, at := range received {
		if at.IsZero() || now.Sub(at) >= webhookFresh {
			return 0
		}
	}
	return slowPollSeconds
}

type tenantStream struct {
	key    streamKey
	cancel context.CancelFunc
}

func run(ctx context.Context, cfg *config.Sync, reg *Registry,
	handle func(ctx context.Context, tenant string, ev *pluginv1.TrackerEvent) error, log *slog.Logger,
	initial, limit time.Duration) {
	want := func(c *config.Config) map[string]streamKey { return streamKeys(c, reg.now()) }
	supervise(ctx, cfg, want, func(runCtx, ctx context.Context, tenant string, key streamKey) (bool, error) {
		return streamOnce(runCtx, ctx, reg, tenant, key, handle, log)
	}, "tracker", log, initial, limit)
}

// streamFunc reads one stream of a tenant until it ends; received reports
// whether any event arrived. Events are handled with runCtx, the stream
// itself lives in ctx.
type streamFunc func(runCtx, ctx context.Context, tenant string, key streamKey) (received bool, err error)

// supervise keeps one stream per tenant that want returns, restarting it
// when its key changes and stopping it when the tenant drops out. It returns
// on ctx done once all streams have stopped. want is evaluated on every
// config load, so time-based parts of the key (the poll interval) follow the
// reload interval.
func supervise(ctx context.Context, cfg *config.Sync, want func(*config.Config) map[string]streamKey,
	stream streamFunc, kind string, log *slog.Logger, initial, limit time.Duration) {
	var wg sync.WaitGroup
	streams := map[string]tenantStream{}
	updates := cfg.Subscribe()
	apply := func() {
		wanted := want(cfg.Current())
		for tenant, s := range streams {
			if w, ok := wanted[tenant]; !ok || !s.key.equal(w) {
				s.cancel()
				delete(streams, tenant)
			}
		}
		for tenant, key := range wanted {
			if _, ok := streams[tenant]; ok {
				continue
			}
			sctx, cancel := context.WithCancel(ctx)
			streams[tenant] = tenantStream{key: key, cancel: cancel}
			wg.Go(func() { ingestTenant(ctx, sctx, tenant, key, stream, kind, log, initial, limit) })
		}
	}
	apply()
	for {
		select {
		case <-ctx.Done():
			wg.Wait() // streams derive from ctx and are already cancelled
			return
		case <-updates:
			apply()
		}
	}
}

// streamKeys maps each tenant with projects and a tracker credential to its
// sorted tracker keys, credential hash and poll interval at now.
func streamKeys(c *config.Config, now time.Time) map[string]streamKey {
	out := map[string]streamKey{}
	for name, t := range c.Tenants {
		if len(t.Projects) == 0 || t.TrackerCredential == nil {
			continue
		}
		k := streamKey{cred: sha256.Sum256(t.TrackerCredential), poll: pollInterval(now, t.TrackerWebhookAt)}
		for _, p := range t.Projects {
			k.keys = append(k.keys, p.TrackerKey)
		}
		slices.Sort(k.keys)
		out[name] = k
	}
	return out
}

// ingestTenant reconnects until ctx (the stream's) ends. Events are handled
// with runCtx, so a key change that cancels ctx never aborts a half-handled event.
func ingestTenant(runCtx, ctx context.Context, tenant string, key streamKey, stream streamFunc, kind string,
	log *slog.Logger, initial, limit time.Duration) {
	backoff := initial
	for ctx.Err() == nil {
		received, err := stream(runCtx, ctx, tenant, key)
		if received {
			backoff = initial
		}
		if ctx.Err() != nil {
			return
		}
		log.Warn("adapter stream ended, reconnecting", "kind", kind, "tenant", tenant, "error", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, limit)
	}
}

// streamOnce reads one stream until it ends; received reports whether any
// event arrived.
func streamOnce(runCtx, ctx context.Context, reg *Registry, tenant string, key streamKey,
	handle func(ctx context.Context, tenant string, ev *pluginv1.TrackerEvent) error, log *slog.Logger) (received bool, err error) {
	c, cred, id, err := reg.trackerClient(ctx, tenant)
	if err != nil {
		return false, err
	}
	stream, err := c.StreamEvents(ctx, &pluginv1.StreamEventsRequest{ProjectKeys: key.keys, Credential: cred, PollIntervalSeconds: key.poll})
	if err != nil {
		return false, reg.rejected(ctx, tenant, []uuid.UUID{id}, err)
	}
	return receive(runCtx, ctx, reg, tenant, []uuid.UUID{id}, stream.Recv, handle, "tracker", log)
}

// receive hands each event of an open stream to handle until the stream ends.
func receive[E interface{ GetExternalId() string }](runCtx, ctx context.Context, reg *Registry, tenant string,
	ids []uuid.UUID, recv func() (E, error), handle func(ctx context.Context, tenant string, ev E) error,
	kind string, log *slog.Logger) (received bool, err error) {
	for {
		ev, err := recv()
		if err == io.EOF {
			return received, nil
		}
		if err != nil {
			return received, reg.rejected(ctx, tenant, ids, err)
		}
		received = true
		if herr := handle(runCtx, tenant, ev); herr != nil {
			log.Error("handle adapter event", "kind", kind, "tenant", tenant, "external_id", ev.GetExternalId(), "error", herr)
		}
	}
}
