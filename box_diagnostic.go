package box

import (
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"time"

	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
)

func (s *Box) logDiagnosticStartup() {
	revision, modified := "unknown", "unknown"
	if build, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range build.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = setting.Value
			case "vcs.modified":
				modified = setting.Value
			}
		}
	}
	s.logger.Info("[diag] event=core_start version=", C.Version, " revision=", revision, " modified=", modified,
		" go=", runtime.Version(), " os=", runtime.GOOS, " arch=", runtime.GOARCH, " log_level=", log.FormatLevel(s.logFactory.Level()))
}

func (s *Box) monitorDiagnostics() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/memory/classes/total:bytes"}}
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			s.logRuntimeDiagnostics(samples)
		}
	}
}

func (s *Box) logRuntimeDiagnostics(samples []metrics.Sample) {
	metrics.Read(samples)
	s.logger.Info("[diag] event=runtime_stats uptime_s=", int64(time.Since(s.createdAt).Seconds()),
		" tracked_connections=", s.connection.Count(), " goroutines=", runtime.NumGoroutine(),
		" go_heap_bytes=", samples[0].Value.Uint64(), " go_runtime_bytes=", samples[1].Value.Uint64())
}
