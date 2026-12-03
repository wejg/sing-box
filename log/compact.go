package log

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type compactLogs struct {
	access  sync.Mutex
	entries map[[sha256.Size]byte]*compactEntry
}

type compactEntry struct {
	first, last pendingEntry
	count       int
}

func newCompactLogs() *compactLogs {
	return &compactLogs{entries: make(map[[sha256.Size]byte]*compactEntry)}
}

func (logs *compactLogs) process(ctx context.Context, level Level, tag, message string, now time.Time) (bool, []pendingEntry) {
	logs.access.Lock()
	defer logs.access.Unlock()
	summaries := logs.flushLocked(now, false)
	if level < LevelError || level > LevelInfo || len(message) > 4096 || len(tag) > 256 || !strings.HasPrefix(message, "[diag] event=") {
		return true, summaries
	}
	header, failure, hasError := strings.Cut(message, " error=")
	fields := strings.Fields(header)
	if !hasError || len(fields) < 2 || fields[1] != "event=connect_failed" && fields[1] != "event=connection_end" {
		return true, summaries
	}
	keyParts := [8]string{strconv.Itoa(int(level)), tag}
	for _, field := range fields[1:] {
		name, value, _ := strings.Cut(field, "=")
		for index, keyName := range []string{"event", "network", "direction", "stage", "destination"} {
			if name == keyName {
				keyParts[index+2] = value
			}
		}
	}
	keyParts[7] = compactErrorTemplate(failure)
	var keyBytes []byte
	for _, part := range keyParts {
		keyBytes = strconv.AppendQuote(keyBytes, part)
	}
	key := sha256.Sum256(keyBytes)
	entry := pendingEntry{ctx, level, tag, message, now}
	if repeated := logs.entries[key]; repeated != nil {
		repeated.last = entry
		repeated.count++
		return false, summaries
	}
	if len(logs.entries) < 128 {
		logs.entries[key] = &compactEntry{first: entry, last: entry, count: 1}
	}
	return true, summaries
}

func (logs *compactLogs) flush(now time.Time, all bool) []pendingEntry {
	logs.access.Lock()
	defer logs.access.Unlock()
	return logs.flushLocked(now, all)
}

func (logs *compactLogs) flushLocked(now time.Time, all bool) []pendingEntry {
	var expired []*compactEntry
	for key, entry := range logs.entries {
		if !all && now.Sub(entry.first.timestamp) < 10*time.Second && !now.Before(entry.last.timestamp) {
			continue
		}
		delete(logs.entries, key)
		if entry.count > 1 {
			expired = append(expired, entry)
		}
	}
	sort.Slice(expired, func(left, right int) bool {
		return expired[left].last.timestamp.Before(expired[right].last.timestamp)
	})
	var summaries []pendingEntry
	for _, entry := range expired {
		_, firstError, _ := strings.Cut(entry.first.message, " error=")
		_, lastError, _ := strings.Cut(entry.last.message, " error=")
		summary := entry.last
		summary.timestamp = now
		summary.message = fmt.Sprintf("[diag] event=log_repeat count=%d window_ms=%d first_seen=%s last_seen=%s first_connection_id=%s last_connection_id=%s first_error=%q last_error=%q last_message=%q", entry.count, entry.last.timestamp.Sub(entry.first.timestamp).Milliseconds(), entry.first.timestamp.Format(time.RFC3339Nano), entry.last.timestamp.Format(time.RFC3339Nano), compactConnectionID(entry.first.ctx), compactConnectionID(entry.last.ctx), firstError, lastError, entry.last.message)
		summaries = append(summaries, summary)
	}
	return summaries
}

func compactConnectionID(ctx context.Context) string {
	if ctx != nil {
		if id, loaded := IDFromContext(ctx); loaded {
			return strconv.FormatUint(uint64(id.ID), 10)
		}
	}
	return "-"
}

func compactErrorTemplate(failure string) string {
	for offset := 0; ; {
		arrow := strings.Index(failure[offset:], "->")
		if arrow < 0 {
			return failure
		}
		arrow += offset
		addressStart := strings.LastIndexByte(failure[:arrow], ' ') + 1
		for _, operation := range []string{"read tcp ", "write tcp ", "read udp ", "write udp "} {
			operationStart := addressStart - len(operation)
			if operationStart < 0 || operationStart > 0 && failure[operationStart-1] != ' ' || failure[operationStart:addressStart] != operation {
				continue
			}
			if _, err := netip.ParseAddrPort(failure[addressStart:arrow]); err == nil {
				portStart := strings.LastIndexByte(failure[:arrow], ':') + 1
				failure = failure[:portStart] + "*" + failure[arrow:]
				arrow = portStart + 1
			}
			break
		}
		offset = arrow + 2
	}
}
