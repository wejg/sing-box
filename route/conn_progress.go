package route

import (
	"context"
	"time"

	"github.com/sagernet/sing/common/logger"
)

func diagnosticReason(reason *string) string {
	if reason == nil {
		return "unknown"
	}
	return *reason
}

func (summary *connectionSummary) observeUpload(bytes int64) {
	summary.observedUpload.Add(bytes)
}

func (summary *connectionSummary) observeDownload(bytes int64) {
	summary.observedDownload.Add(bytes)
	if bytes > 0 {
		summary.firstDownload.CompareAndSwap(0, time.Since(summary.startedAt).Nanoseconds())
	}
}

func (summary *connectionSummary) monitor(ctx context.Context, log logger.ContextLogger) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	progress := connectionProgress{previous: summary.startedAt}
	for {
		select {
		case <-summary.finished:
			return
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			progress.log(ctx, log, summary, now)
		}
	}
}

type connectionProgress struct {
	previous         time.Time
	upload, download int64
	idle             bool
}

func (progress *connectionProgress) log(ctx context.Context, log logger.ContextLogger, summary *connectionSummary, now time.Time) {
	upload, download := summary.observedUpload.Load(), summary.observedDownload.Load()
	idle := upload == progress.upload && download == progress.download
	if !idle || !progress.idle {
		log.InfoContext(ctx, "[diag] event=connection_progress network=", summary.network,
			" destination=", summary.destination, " interval_ms=", now.Sub(progress.previous).Milliseconds(),
			" up_bytes=", upload-progress.upload, " down_bytes=", download-progress.download,
			" total_up_bytes=", upload, " total_down_bytes=", download,
			" first_down_ns=", summary.firstDownload.Load())
	}
	progress.previous, progress.upload, progress.download, progress.idle = now, upload, download, idle
}
