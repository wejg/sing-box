package log

import (
	"context"
	"io"
	"os"
	"time"

	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
)

type Options struct {
	Context        context.Context
	Options        option.LogOptions
	Observable     bool
	DefaultWriter  io.Writer
	BaseTime       time.Time
	PlatformWriter PlatformWriter
}

func New(options Options) (Factory, error) {
	logOptions := options.Options
	if logOptions.RetentionDays < 0 || logOptions.MaxFileBytes < 0 || logOptions.MaxTotalBytes < 0 {
		return nil, E.New("negative log retention limit")
	}
	if logOptions.RetentionDays != 0 || logOptions.MaxFileBytes != 0 || logOptions.MaxTotalBytes != 0 {
		if logOptions.Output == "" || logOptions.Output == "stdout" || logOptions.Output == "stderr" || logOptions.RetentionDays < 1 || logOptions.RetentionDays > 365 || logOptions.MaxFileBytes == 0 || logOptions.MaxFileBytes > logOptions.MaxTotalBytes {
			return nil, E.New("log retention requires a file output, retention_days 1..365 and 0 < max_file_bytes <= max_total_bytes")
		}
	}

	if logOptions.Disabled {
		return NewNOPFactory(), nil
	}

	var logWriter io.Writer
	var logFilePath string

	switch logOptions.Output {
	case "":
		logWriter = options.DefaultWriter
		if logWriter == nil {
			logWriter = os.Stderr
		}
	case "stderr":
		logWriter = os.Stderr
	case "stdout":
		logWriter = os.Stdout
	default:
		logWriter = io.Discard
		logFilePath = logOptions.Output
	}
	logFormatter := Formatter{
		BaseTime:         options.BaseTime,
		DisableColors:    logOptions.DisableColor || logFilePath != "",
		DisableTimestamp: !logOptions.Timestamp && logFilePath != "",
		FullTimestamp:    logOptions.Timestamp,
		TimestampFormat:  "-0700 2006-01-02 15:04:05",
	}
	factory := NewDefaultFactory(
		options.Context,
		logFormatter,
		logWriter,
		logFilePath,
		options.PlatformWriter,
		options.Observable,
	)
	fileFactory := factory.(*defaultFactory)
	fileFactory.retention = logOptions
	if logOptions.Compact {
		fileFactory.compact = newCompactLogs()
	}
	if logOptions.Level != "" {
		logLevel, err := ParseLevel(logOptions.Level)
		if err != nil {
			return nil, E.Cause(err, "parse log level")
		}
		factory.SetLevel(logLevel)
	} else {
		factory.SetLevel(LevelTrace)
	}
	return factory, nil
}
