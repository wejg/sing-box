package log

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sagernet/sing/service/filemanager"
)

const logArchiveTimeLayout = "20060102T150405.000000000Z"

type retentionState struct {
	CapacityEvictedBytes  int64  `json:"capacity_evicted_bytes"`
	LastCapacityEviction  string `json:"last_capacity_eviction_utc,omitempty"`
	OversizedDroppedBytes int64  `json:"oversized_dropped_bytes,omitempty"`
}

type rollingWriter struct {
	access            sync.Mutex
	ctx               context.Context
	path              string
	file              *os.File
	day               string
	size              int64
	archiveBytes      int64
	maxFile, maxTotal int64
	retention         time.Duration
	state             retentionState
	stateLoaded       bool
	closed            bool
	maintenanceNeeded bool
}

func isLogArchive(base, name string) bool {
	if !strings.HasPrefix(name, base+".") {
		return false
	}
	suffix := strings.TrimPrefix(name, base+".")
	stamp, err := time.Parse(logArchiveTimeLayout, suffix)
	return err == nil && stamp.Format(logArchiveTimeLayout) == suffix
}

func newRollingWriter(ctx context.Context, path string, maxFile, maxTotal int64, days int) (*rollingWriter, error) {
	return &rollingWriter{ctx: ctx, path: filemanager.BasePath(ctx, path), maxFile: maxFile, maxTotal: maxTotal, retention: time.Duration(days) * 24 * time.Hour, maintenanceNeeded: true}, nil
}

func (writer *rollingWriter) open() error {
	if info, err := os.Lstat(writer.path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("log output is not a regular file: %s", writer.path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := filemanager.OpenFile(writer.ctx, writer.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	writer.file, writer.size, writer.day = file, info.Size(), info.ModTime().UTC().Format("20060102")
	return nil
}

func (writer *rollingWriter) rotate(stamp time.Time) error {
	file := writer.file
	writer.file = nil
	if err := file.Close(); err != nil {
		return err
	}
	archive := writer.path + "." + stamp.UTC().Format(logArchiveTimeLayout)
	for {
		_, err := os.Lstat(archive)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			_ = writer.open()
			return err
		}
		stamp = stamp.Add(time.Nanosecond)
		archive = writer.path + "." + stamp.UTC().Format(logArchiveTimeLayout)
	}
	if err := os.Rename(writer.path, archive); err != nil {
		_ = writer.open()
		return err
	}
	return writer.open()
}

func (writer *rollingWriter) saveState() error {
	data, err := json.Marshal(writer.state)
	if err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(writer.path), ".log-retention-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err = temporary.Write(data); err != nil {
		_ = temporary.Close()
		return err
	}
	if err = temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), writer.path+".retention.json")
}

func (writer *rollingWriter) maintain(now time.Time, incoming int64) error {
	if writer.closed {
		return os.ErrClosed
	}
	writer.maintenanceNeeded = true
	if !writer.stateLoaded {
		if info, err := os.Lstat(writer.path + ".retention.json"); err == nil && info.Mode().IsRegular() && info.Size() <= 64*1024 {
			if data, readErr := os.ReadFile(writer.path + ".retention.json"); readErr == nil {
				_ = json.Unmarshal(data, &writer.state)
			}
		}
		writer.stateLoaded = true
	}
	if writer.file == nil {
		if err := writer.open(); err != nil {
			return err
		}
	}
	info, err := writer.file.Stat()
	if err != nil {
		return err
	}
	writer.size = info.Size()
	if writer.size > 0 && (writer.day != now.UTC().Format("20060102") || writer.size+incoming > writer.maxFile) {
		if err = writer.rotate(info.ModTime()); err != nil {
			return err
		}
	}
	if writer.size == 0 {
		writer.day = now.UTC().Format("20060102")
	}
	entries, err := os.ReadDir(filepath.Dir(writer.path))
	if err != nil {
		return err
	}
	type archive struct {
		path     string
		size     int64
		modified time.Time
	}
	var archives []archive
	total := writer.size + incoming
	cutoff := now.Add(-writer.retention)
	for _, entry := range entries {
		if !isLogArchive(filepath.Base(writer.path), entry.Name()) || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			if errors.Is(infoErr, os.ErrNotExist) {
				continue
			}
			return infoErr
		}
		if !info.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(filepath.Dir(writer.path), entry.Name())
		if info.ModTime().Before(cutoff) {
			if err = os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		total += info.Size()
		archives = append(archives, archive{path, info.Size(), info.ModTime()})
	}
	sort.Slice(archives, func(left, right int) bool {
		if archives[left].modified.Equal(archives[right].modified) {
			return archives[left].path < archives[right].path
		}
		return archives[left].modified.Before(archives[right].modified)
	})
	for _, archive := range archives {
		if total <= writer.maxTotal {
			break
		}
		writer.state.CapacityEvictedBytes += archive.size
		writer.state.LastCapacityEviction = now.UTC().Format(time.RFC3339Nano)
		if err = writer.saveState(); err != nil {
			return err
		}
		if err = os.Remove(archive.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		total -= archive.size
	}
	writer.archiveBytes = total - writer.size - incoming
	writer.maintenanceNeeded = false
	return nil
}

func (writer *rollingWriter) Maintain() error {
	writer.access.Lock()
	defer writer.access.Unlock()
	return writer.maintain(time.Now(), 0)
}

func (writer *rollingWriter) Write(data []byte) (int, error) {
	writer.access.Lock()
	defer writer.access.Unlock()
	if writer.closed {
		return 0, os.ErrClosed
	}
	if writer.file == nil {
		if err := writer.maintain(time.Now(), 0); err != nil {
			return 0, err
		}
	}
	original := len(data)
	if int64(len(data)) > writer.maxFile {
		writer.state.OversizedDroppedBytes += int64(len(data))
		if err := writer.saveState(); err != nil {
			return 0, err
		}
		marker := []byte(fmt.Sprintf("[diag] event=log_record_omitted bytes=%d\n", len(data)))
		if int64(len(marker)) > writer.maxFile {
			return original, nil
		}
		data = marker
	}
	now := time.Now()
	if writer.maintenanceNeeded || writer.day != now.UTC().Format("20060102") || writer.size+int64(len(data)) > writer.maxFile || writer.archiveBytes+writer.size+int64(len(data)) > writer.maxTotal {
		if err := writer.maintain(now, int64(len(data))); err != nil {
			return 0, err
		}
	}
	count, err := writer.file.Write(data)
	writer.size += int64(count)
	if err == nil && count != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return count, err
	}
	return original, nil
}

func (writer *rollingWriter) Close() error {
	writer.access.Lock()
	defer writer.access.Unlock()
	writer.closed = true
	if writer.file == nil {
		return nil
	}
	err := writer.file.Close()
	writer.file = nil
	return err
}
