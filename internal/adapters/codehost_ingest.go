package adapters

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"log/slog"
	"slices"
	"time"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	"github.com/orchivio/orchestrator/internal/config"
)

// RunCodeHost reads the code host event stream of every tenant with repos and
// an active code host connection and hands each event to handle. Like Run it
// follows config changes: a tenant's stream is (re)started when its repos or
// code host credentials change. Adapters without supports_review_events get
// no stream.
func RunCodeHost(ctx context.Context, cfg *config.Sync, reg *Registry,
	handle func(ctx context.Context, tenant string, ev *pluginv1.CodeHostEvent) error, log *slog.Logger) {
	runCodeHost(ctx, cfg, reg, handle, log, initialBackoff, maxBackoff)
}

func runCodeHost(ctx context.Context, cfg *config.Sync, reg *Registry,
	handle func(ctx context.Context, tenant string, ev *pluginv1.CodeHostEvent) error, log *slog.Logger,
	initial, limit time.Duration) {
	want := func(c *config.Config) map[string]streamKey { return codeHostKeys(c, reg.now()) }
	supervise(ctx, cfg, want, func(runCtx, ctx context.Context, tenant string, key streamKey) (bool, error) {
		return codeHostStreamOnce(runCtx, ctx, reg, tenant, key, handle, log)
	}, "codehost", log, initial, limit)
}

// codeHostKeys maps each tenant with repos and code host credentials to its
// sorted repos, the hash of all its credentials and the poll interval at now.
func codeHostKeys(c *config.Config, now time.Time) map[string]streamKey {
	out := map[string]streamKey{}
	for name, t := range c.Tenants {
		if len(t.CodeHostCredentials) == 0 {
			continue
		}
		var repos []string
		for _, p := range t.Projects {
			for _, r := range p.Repos {
				repos = append(repos, r.Slug)
			}
		}
		if len(repos) == 0 {
			continue
		}
		slices.Sort(repos)
		h := sha256.New()
		for _, cred := range t.CodeHostCredentials {
			_ = binary.Write(h, binary.BigEndian, uint64(len(cred))) // length prefix keeps ["ab","c"] != ["a","bc"]
			h.Write(cred)
		}
		k := streamKey{keys: slices.Compact(repos), poll: pollInterval(now, t.CodeHostWebhookAt...)}
		copy(k.cred[:], h.Sum(nil))
		out[name] = k
	}
	return out
}

// codeHostStreamOnce reads one code host stream until it ends; without
// supports_review_events it idles until the stream's ctx ends.
func codeHostStreamOnce(runCtx, ctx context.Context, reg *Registry, tenant string, key streamKey,
	handle func(ctx context.Context, tenant string, ev *pluginv1.CodeHostEvent) error, log *slog.Logger) (bool, error) {
	cn, creds, ids, err := reg.codeHostConn(ctx, tenant)
	if err != nil {
		return false, err
	}
	cn.mu.Lock()
	supported := cn.reviews
	cn.mu.Unlock()
	if !supported {
		log.Info("code host adapter has no review events, no stream", "tenant", tenant)
		<-ctx.Done()
		return false, nil
	}
	stream, err := pluginv1.NewCodeHostAdapterClient(cn.cc).StreamEvents(ctx, &pluginv1.StreamCodeHostEventsRequest{Repos: key.keys, Credentials: creds,
		PollIntervalSeconds: key.poll})
	if err != nil {
		return false, reg.rejected(ctx, tenant, ids, err)
	}
	return receive(runCtx, ctx, reg, tenant, ids, stream.Recv, handle, "codehost", log)
}
