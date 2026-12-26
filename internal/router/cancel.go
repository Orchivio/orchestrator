package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/orchivio/orchestrator/contract/redact"
	"github.com/orchivio/orchestrator/internal/classifier"
	"github.com/orchivio/orchestrator/internal/config"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
)

// Who cancelled a run, as recorded in the run_cancelled event.
const (
	CancelByAPI      = "api"
	CancelByUnassign = "unassign"
	CancelByComment  = "comment"

	TextRunCancelled  = "Run abgebrochen."
	TextCancelTooLate = "Abbruch kam zu spät: Der Run war schon fertig."
	eventRunCancelled = "run_cancelled"
	mentionPrefix     = "@"
)

// ErrRunFinished is returned when cancelling a run that already ended.
var ErrRunFinished = errors.New("run finished")

var stopWords = []string{"stopp", "stop", "abbrechen", "cancel"}

// IsStopComment reports whether the comment, without its @mentions, is exactly one stop word.
func IsStopComment(body string) bool {
	// ponytail: a mention is any word starting with "@"; adapters that render mentions otherwise need their own strip
	words := strings.Fields(body)
	words = slices.DeleteFunc(words, func(w string) bool { return strings.HasPrefix(w, mentionPrefix) })
	return len(words) == 1 && slices.Contains(stopWords, strings.ToLower(words[0]))
}

// Finished reports whether state is an end state.
func Finished(state string) bool {
	return state == StateSucceeded || state == StateFailed || state == StateCancelled
}

// Cancel stops the run: a classifying, queued or waiting run is cancelled now;
// a running or pushing run is flagged and its worker stops it. by names who
// cancelled (CancelBy*). A finished run is ErrRunFinished.
func (r *Router) Cancel(ctx context.Context, run *Run, by string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancel(ctx, run, by)
}

// cancel is Cancel with r.mu held.
func (r *Router) cancel(ctx context.Context, run *Run, by string) error {
	updated, err := r.store.CancelRun(ctx, run.ID)
	if err != nil {
		return fmt.Errorf("cancel run %s: %w", run.ID, err)
	}
	if updated == nil {
		return fmt.Errorf("cancel run %s: %w", run.ID, ErrRunFinished)
	}
	*run = *updated
	if err := r.store.AppendEvent(ctx, run.Tenant, run.ID, eventRunCancelled, map[string]string{"by": by}); err != nil {
		slog.Error("record run_cancelled event failed", "run", run.ID, "err", err)
	}
	if run.State == StateCancelled {
		r.cancellation().Finish(ctx, *run)
	}
	return nil
}

// cancelFromTicket cancels the conversation's active run for an unassign or
// stop comment; nothing without an active run, a notice without the tasks role.
func (r *Router) cancelFromTicket(ctx context.Context, tenant string, p config.Project, conv *Conversation,
	ev *pluginv1.TrackerEvent, by string) error {
	if conv == nil {
		return nil
	}
	active, err := r.store.ActiveRun(ctx, conv.ID)
	if err != nil {
		return fmt.Errorf("active run %s: %w", conv.TicketRef, err)
	}
	if active == nil {
		return nil
	}
	system, err := r.tracker.AdapterName(ctx, tenant)
	if err != nil {
		return fmt.Errorf("adapter name of tenant %s: %w", tenant, err)
	}
	if !classifier.HasTasksRole(p, classifier.Identities(system, ev.GetActor())) {
		return r.reporter.Notice(ctx, tenant, ev.GetTicketRef(), NoticeMissingRole)
	}
	err = r.cancel(ctx, active, by)
	if errors.Is(err, ErrRunFinished) {
		return nil
	}
	return err
}

// cancelReason names the ticket trigger that cancels, if ev is one.
func cancelReason(ev *pluginv1.TrackerEvent) (string, bool) {
	switch {
	case ev.GetKind() == pluginv1.TrackerEvent_UNASSIGNED:
		return CancelByUnassign, true
	case ev.GetKind() == pluginv1.TrackerEvent_COMMENTED && ev.GetMentionsBot() && IsStopComment(ev.GetBody()):
		return CancelByComment, true
	}
	return "", false
}

func (r *Router) cancellation() Cancellation {
	return Cancellation{Cfg: r.cfg, Tracker: r.tracker, Store: r.store, Revoker: r.codeHost, Reporter: r.reporter}
}

// CancelStore is the persistence a Cancellation needs.
type CancelStore interface {
	EventAppender
	IssuedCredentialIDs(ctx context.Context, runID uuid.UUID) ([]string, error)
}

// Cancellation finishes runs that reached cancelled; router and orchestrator
// both end runs that way.
type Cancellation struct {
	Cfg      *config.Sync
	Tracker  Tracker
	Store    CancelStore
	Revoker  Revoker
	Reporter Reporter
}

// Finish records the cancelled state, applies its ticket status, revokes the
// run's credentials and tells the ticket. All steps are best effort: the state
// is already durable.
func (c Cancellation) Finish(ctx context.Context, run Run) {
	if err := c.Store.AppendEvent(ctx, run.Tenant, run.ID, eventRunState, map[string]string{"state": StateCancelled}); err != nil {
		slog.Error("record state event failed", "run", run.ID, "err", err)
	}
	ApplyStatus(ctx, c.Cfg, c.Tracker, c.Store, run, StateCancelled)
	RevokeIssued(ctx, c.Store, c.Revoker, run)
	text := TextRunCancelled + RunIDSuffix(run.ID) // a notice carries no run id of its own
	if err := c.Reporter.Notice(ctx, run.Tenant, run.TicketRef, text); err != nil {
		slog.Warn("cancel notice not posted", "run", run.ID, "ticket", run.TicketRef, "err", err)
	}
}

// RevokeIssued withdraws every repo credential issued to the run; best effort,
// the credentials expire on their own.
func RevokeIssued(ctx context.Context, st CancelStore, revoker Revoker, run Run) {
	ids, err := st.IssuedCredentialIDs(ctx, run.ID)
	if err != nil {
		slog.Warn("issued credentials of run unknown, not revoked", "run", run.ID, "error", err)
		return
	}
	Revoke(ctx, revoker, run, ids...)
}

// Revoke withdraws the given credentials, each call bounded by AdapterCallTimeout.
func Revoke(ctx context.Context, revoker Revoker, run Run, ids ...string) {
	for _, id := range ids {
		callCtx, cancel := context.WithTimeout(ctx, AdapterCallTimeout)
		err := revoker.RevokeRepoCredentials(callCtx, run.Tenant, id)
		cancel()
		if err != nil {
			slog.Warn("revoke repo credentials failed", "run", run.ID, "error", redact.String(err.Error()))
		}
	}
}
