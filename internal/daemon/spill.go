package daemon

import (
	"context"
	"log/slog"
	"time"

	"github.com/webtile-oss/scrape/internal/service"
)

// runSpillCleanup removes expired batch spill directories under root, then the oldest ones while the spill directories
// total more than service.SpillMaxBytes. It does this once at start and then every interval until ctx is done. Each
// sweep logs the removed counts at info. A failed sweep logs its error at warn.
func runSpillCleanup(ctx context.Context, logger *slog.Logger, root string, maxAge, interval time.Duration) {
	sweep := func() {
		removed, err := service.CleanupSpill(root, maxAge, time.Now())
		if err != nil {
			logger.Warn("spill cleanup failed", "root", root, "removed", removed, "error", err)
			return
		}
		capRemoved, err := service.EnforceSpillCap(root, service.SpillMaxBytes)
		if err != nil {
			logger.Warn("spill cap failed", "root", root, "removed", capRemoved, "error", err)
			return
		}
		logger.Info("spill cleanup", "root", root, "removed", removed, "capRemoved", capRemoved)
	}
	sweep()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep()
		}
	}
}
