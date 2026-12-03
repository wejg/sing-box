package log

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	F "github.com/sagernet/sing/common/format"
	"github.com/sagernet/sing/common/observable"
	"github.com/sagernet/sing/service/filemanager"
)

var _ ObservableFactory = (*defaultFactory)(nil)

const (
	logQueueEntries = 512
	logQueueBytes   = 1024 * 1024
	logCloseTimeout = 250 * time.Millisecond
)

type defaultFactory struct {
	ctx                context.Context
	formatter          Formatter
	platformFormatter  Formatter
	writer             io.Writer
	file               io.Closer
	retention          option.LogOptions
	compact            *compactLogs
	stop               chan struct{}
	workerDone         chan struct{}
	closeOnce          sync.Once
	outputAccess       sync.Mutex
	queueAccess        sync.Mutex
	queue              chan pendingEntry
	queuedBytes        int
	droppedEntries     atomic.Uint64
	droppedBytes       atomic.Uint64
	reportedDrops      uint64
	sinkErrors         uint64
	sinkLostEntries    uint64
	sinkLostBytes      uint64
	reportedSinkErrors uint64
	lastSinkError      error
	lastFallback       time.Time
	closeErr           error
	closed             atomic.Bool
	filePath           string
	platformWriters    atomic.Pointer[[]PlatformWriter]
	needConsole        bool
	needObservable     bool
	level              Level
	subscriber         *observable.Subscriber[Entry]
	observer           *observable.Observer[Entry]
	startAccess        sync.Mutex
	started            atomic.Bool
	pendingEntries     []pendingEntry
}

type pendingEntry struct {
	ctx       context.Context
	level     Level
	tag       string
	message   string
	timestamp time.Time
}

func NewDefaultFactory(
	ctx context.Context,
	formatter Formatter,
	writer io.Writer,
	filePath string,
	platformWriter PlatformWriter,
	needObservable bool,
) ObservableFactory {
	factory := &defaultFactory{
		ctx:       ctx,
		formatter: formatter,
		platformFormatter: Formatter{
			BaseTime:         formatter.BaseTime,
			DisableLineBreak: true,
		},
		writer:         writer,
		filePath:       filePath,
		needConsole:    writer != io.Discard || filePath != "",
		needObservable: needObservable,
		level:          LevelTrace,
		subscriber:     observable.NewSubscriber[Entry](128),
		stop:           make(chan struct{}),
	}
	if platformWriter != nil {
		factory.platformWriters.Store(&[]PlatformWriter{platformWriter})
	}
	/*if platformWriter != nil {
		factory.platformFormatter.DisableColors = platformWriter.DisableColors()
	}*/
	return factory
}

func (f *defaultFactory) Start() error {
	var err error
	if f.filePath != "" {
		var logFile io.WriteCloser
		var openErr error
		if f.retention.RetentionDays > 0 {
			logFile, openErr = newRollingWriter(f.ctx, f.filePath, f.retention.MaxFileBytes, f.retention.MaxTotalBytes, f.retention.RetentionDays)
		} else {
			logFile, openErr = filemanager.OpenFile(f.ctx, f.filePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		}
		if openErr != nil {
			err = openErr
		} else {
			f.writer = logFile
			f.file = logFile
		}
		f.needConsole = f.writer != io.Discard
	}
	if f.needObservable {
		f.observer = observable.NewObserver[Entry](f.subscriber, 64)
	}
	f.startAccess.Lock()
	if f.compact != nil || f.retention.RetentionDays > 0 {
		f.queue = make(chan pendingEntry, logQueueEntries)
		f.workerDone = make(chan struct{})
		go f.maintainLogs()
	}
	pendingEntries := f.pendingEntries
	f.pendingEntries = nil
	f.started.Store(true)
	f.startAccess.Unlock()
	for _, entry := range pendingEntries {
		f.output(entry.ctx, entry.level, entry.tag, entry.message, entry.timestamp)
	}
	return err
}

func (f *defaultFactory) Close() error {
	f.closeOnce.Do(func() {
		f.queueAccess.Lock()
		f.closed.Store(true)
		f.queueAccess.Unlock()
		close(f.stop)
		if f.workerDone != nil {
			select {
			case <-f.workerDone:
			case <-time.After(logCloseTimeout):
			}
			return
		}
		f.startAccess.Lock()
		f.pendingEntries = nil
		f.startAccess.Unlock()
		f.outputAccess.Lock()
		defer f.outputAccess.Unlock()
		f.closeErr = common.Close(f.file, f.subscriber)
	})
	if f.workerDone != nil {
		select {
		case <-f.workerDone:
			return f.closeErr
		default:
			return nil
		}
	}
	return f.closeErr
}

func (f *defaultFactory) maintainLogs() {
	defer close(f.workerDone)
	defer func() {
		f.outputAccess.Lock()
		defer f.outputAccess.Unlock()
		f.closeErr = common.Close(f.file, f.subscriber)
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastMaintenance := time.Now()
	f.outputAccess.Lock()
	f.maintainLogFile()
	f.reportLogLoss(lastMaintenance)
	f.outputAccess.Unlock()
	for {
		select {
		case <-f.stop:
			for {
				select {
				case entry := <-f.queue:
					f.consumeLog(entry)
				default:
					f.outputAccess.Lock()
					if f.compact != nil {
						for _, entry := range f.compact.flush(time.Now(), true) {
							f.writeLog(entry.ctx, entry.level, entry.tag, entry.message, entry.timestamp)
						}
					}
					f.reportLogLoss(time.Now())
					f.outputAccess.Unlock()
					return
				}
			}
		case entry := <-f.queue:
			f.consumeLog(entry)
		case now := <-ticker.C:
			f.outputAccess.Lock()
			if f.compact != nil {
				for _, entry := range f.compact.flush(now, false) {
					f.writeLog(entry.ctx, entry.level, entry.tag, entry.message, entry.timestamp)
				}
			}
			if now.Sub(lastMaintenance) >= time.Minute {
				lastMaintenance = now
				f.maintainLogFile()
			}
			f.reportLogLoss(now)
			f.outputAccess.Unlock()
		}
	}
}

func (f *defaultFactory) maintainLogFile() {
	if writer, ok := f.file.(*rollingWriter); ok {
		if err := writer.Maintain(); err != nil {
			f.sinkErrors++
			f.lastSinkError = err
		}
	}
}

func (f *defaultFactory) reportLogLoss(now time.Time) {
	dropped := f.droppedEntries.Load()
	if dropped > f.reportedDrops {
		message := fmt.Sprintf("[diag] event=log_dropped reason=queue_full total_dropped_entries=%d total_dropped_bytes=%d", dropped, f.droppedBytes.Load())
		if f.writeToSinks(context.Background(), LevelWarn, "log", message, now) == nil {
			f.reportedDrops = dropped
		}
	}
	if f.sinkErrors > f.reportedSinkErrors {
		message := fmt.Sprintf("[diag] event=log_sink_error total_errors=%d total_dropped_entries=%d total_dropped_bytes=%d error=%v", f.sinkErrors, f.sinkLostEntries, f.sinkLostBytes, f.lastSinkError)
		if f.writeToSinks(context.Background(), LevelWarn, "log", message, now) == nil {
			f.reportedSinkErrors = f.sinkErrors
		} else if f.lastFallback.IsZero() || now.Sub(f.lastFallback) >= time.Minute {
			f.lastFallback = now
			_, _ = fmt.Fprintln(os.Stderr, message)
		}
	}
}

func (f *defaultFactory) consumeLog(entry pendingEntry) {
	f.queueAccess.Lock()
	f.queuedBytes -= len(entry.tag) + len(entry.message)
	f.queueAccess.Unlock()
	f.outputAccess.Lock()
	defer f.outputAccess.Unlock()
	f.outputDirect(entry.ctx, entry.level, entry.tag, entry.message, entry.timestamp)
}

func (f *defaultFactory) AttachPlatformWriter(writer PlatformWriter) {
	writers := append(f.loadPlatformWriters(), writer)
	f.platformWriters.Store(&writers)
}

func (f *defaultFactory) loadPlatformWriters() []PlatformWriter {
	writers := f.platformWriters.Load()
	if writers == nil {
		return nil
	}
	return *writers
}

func (f *defaultFactory) Level() Level {
	return f.level
}

func (f *defaultFactory) SetLevel(level Level) {
	f.level = level
}

func (f *defaultFactory) Logger() ContextLogger {
	return f.NewLogger("")
}

func (f *defaultFactory) NewLogger(tag string) ContextLogger {
	return &observableLogger{f, tag}
}

func (f *defaultFactory) Subscribe() (subscription observable.Subscription[Entry], done <-chan struct{}, err error) {
	return f.observer.Subscribe()
}

func (f *defaultFactory) UnSubscribe(sub observable.Subscription[Entry]) {
	f.observer.UnSubscribe(sub)
}

func (f *defaultFactory) output(ctx context.Context, level Level, tag string, message string, timestamp time.Time) {
	if f.queue != nil && level > LevelFatal {
		size := len(tag) + len(message)
		entryContext := context.Background()
		if ctx != nil {
			if id, loaded := IDFromContext(ctx); loaded {
				entryContext = ContextWithID(entryContext, id)
			}
		}
		f.queueAccess.Lock()
		defer f.queueAccess.Unlock()
		if f.closed.Load() {
			return
		}
		if size <= logQueueBytes-f.queuedBytes {
			select {
			case f.queue <- pendingEntry{entryContext, level, tag, message, timestamp}:
				f.queuedBytes += size
				return
			default:
			}
		}
		f.droppedEntries.Add(1)
		f.droppedBytes.Add(uint64(size))
		return
	}
	if f.queue != nil {
		f.outputAccess.Lock()
		defer f.outputAccess.Unlock()
	}
	if f.closed.Load() && level > LevelFatal {
		return
	}
	f.outputDirect(ctx, level, tag, message, timestamp)
}

func (f *defaultFactory) outputDirect(ctx context.Context, level Level, tag string, message string, timestamp time.Time) {
	if f.compact != nil && level <= f.level {
		emit, summaries := f.compact.process(ctx, level, tag, message, timestamp)
		for _, entry := range summaries {
			f.writeLog(entry.ctx, entry.level, entry.tag, entry.message, entry.timestamp)
		}
		if !emit {
			return
		}
	}
	f.writeLog(ctx, level, tag, message, timestamp)
}

func (f *defaultFactory) writeLog(ctx context.Context, level Level, tag string, message string, timestamp time.Time) {
	if err := f.writeToSinks(ctx, level, tag, message, timestamp); err != nil && f.queue != nil {
		f.sinkErrors++
		f.sinkLostEntries++
		f.sinkLostBytes += uint64(len(tag) + len(message))
		f.lastSinkError = err
	}
}

func (f *defaultFactory) writeToSinks(ctx context.Context, level Level, tag string, message string, timestamp time.Time) error {
	var writeErr error
	if level <= f.level && (f.needConsole || level == LevelPanic || level == LevelFatal) {
		formatted := f.formatter.Format(ctx, level, tag, message, timestamp)
		if level == LevelPanic {
			panic(formatted)
		}
		_, writeErr = f.writer.Write([]byte(formatted))
		if level == LevelFatal {
			os.Exit(1)
		}
	}
	if f.needObservable {
		f.subscriber.Emit(Entry{level, f.formatter.FormatSimple(ctx, tag, message)})
	}
	platformWriters := f.loadPlatformWriters()
	if len(platformWriters) > 0 {
		platformMessage := f.platformFormatter.Format(ctx, level, tag, message, timestamp)
		for _, platformWriter := range platformWriters {
			platformWriter.WriteMessage(level, platformMessage)
		}
	}
	return writeErr
}

var _ ContextLogger = (*observableLogger)(nil)

type observableLogger struct {
	*defaultFactory
	tag string
}

func (l *observableLogger) Log(ctx context.Context, level Level, args []any) {
	if l.closed.Load() && level > LevelFatal {
		return
	}
	level = OverrideLevelFromContext(level, ctx)
	if l.compact != nil && level > l.level {
		return
	}
	platformWriters := l.loadPlatformWriters()
	if level > l.level && len(platformWriters) == 0 && !l.needObservable {
		return
	}
	nowTime := time.Now()
	message := F.ToString(args...)
	if !l.started.Load() && level != LevelFatal && level != LevelPanic {
		l.startAccess.Lock()
		if !l.started.Load() {
			l.pendingEntries = append(l.pendingEntries, pendingEntry{ctx, level, l.tag, message, nowTime})
			l.startAccess.Unlock()
			return
		}
		l.startAccess.Unlock()
	}
	l.output(ctx, level, l.tag, message, nowTime)
}

func (l *observableLogger) Trace(args ...any) {
	l.TraceContext(context.Background(), args...)
}

func (l *observableLogger) Debug(args ...any) {
	l.DebugContext(context.Background(), args...)
}

func (l *observableLogger) Info(args ...any) {
	l.InfoContext(context.Background(), args...)
}

func (l *observableLogger) Warn(args ...any) {
	l.WarnContext(context.Background(), args...)
}

func (l *observableLogger) Error(args ...any) {
	l.ErrorContext(context.Background(), args...)
}

func (l *observableLogger) Fatal(args ...any) {
	l.FatalContext(context.Background(), args...)
}

func (l *observableLogger) Panic(args ...any) {
	l.PanicContext(context.Background(), args...)
}

func (l *observableLogger) TraceContext(ctx context.Context, args ...any) {
	l.Log(ctx, LevelTrace, args)
}

func (l *observableLogger) DebugContext(ctx context.Context, args ...any) {
	l.Log(ctx, LevelDebug, args)
}

func (l *observableLogger) InfoContext(ctx context.Context, args ...any) {
	l.Log(ctx, LevelInfo, args)
}

func (l *observableLogger) WarnContext(ctx context.Context, args ...any) {
	l.Log(ctx, LevelWarn, args)
}

func (l *observableLogger) ErrorContext(ctx context.Context, args ...any) {
	l.Log(ctx, LevelError, args)
}

func (l *observableLogger) FatalContext(ctx context.Context, args ...any) {
	l.Log(ctx, LevelFatal, args)
}

func (l *observableLogger) PanicContext(ctx context.Context, args ...any) {
	l.Log(ctx, LevelPanic, args)
}
