package egg

import (
	"context"

	"github.com/ehrlich-b/wingthing/internal/agent"
	"github.com/ehrlich-b/wingthing/internal/lineio"
	"golang.org/x/sys/unix"
)

// The per-session read budget also covers the journal, hooks, record endings
// and subsequent events. Oversized suffixes are only streamed to the delimiter.
const maxLifecycleSourceBytes = agent.MaxOutputLine + (4 << 20)

// TryReadSessionLifecycleBounded preserves native identity and journal locking,
// while sharing the catalog's finite budget and cancellation across imports.
func TryReadSessionLifecycleBounded(ctx context.Context, dir, agent, cwd, home, providerID string, alive bool, after int64, limit int, remaining *int64) (SessionView, error) {
	if remaining == nil || *remaining <= 0 {
		return SessionView{}, lineio.ErrReadBudget
	}
	if err := ctx.Err(); err != nil {
		return SessionView{}, err
	}
	sourceRemaining := int64(maxLifecycleSourceBytes)
	budget := lineio.NewReadBudget(ctx, remaining, &sourceRemaining)
	return readSessionLifecycle(dir, agent, cwd, home, providerID, alive, after, limit, unix.LOCK_EX|unix.LOCK_NB, budget)
}
