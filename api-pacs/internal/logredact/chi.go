package logredact

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/go-chi/chi/v5/middleware"
)

// AccessLogFormatter is chi's default access log line with the request URI
// redacted (UIDs hashed, patient demographics removed).
type AccessLogFormatter struct {
	middleware.DefaultLogFormatter
}

// NewAccessLogFormatter writes to stdout like chi's middleware.Logger.
func NewAccessLogFormatter() *AccessLogFormatter {
	return &AccessLogFormatter{middleware.DefaultLogFormatter{
		Logger:  log.New(NewWriter(os.Stdout), "", log.LstdFlags),
		NoColor: true,
	}}
}

// NewLogEntry logs a redacted copy of the request; the handler still gets
// the original.
func (f *AccessLogFormatter) NewLogEntry(r *http.Request) middleware.LogEntry {
	redacted := *r
	redacted.RequestURI = RequestURI(r.RequestURI)
	if r.URL != nil {
		u := *r.URL
		u.RawQuery = Query(r.URL.RawQuery)
		u.Path, u.RawPath = Path(r.URL.Path), ""
		redacted.URL = &u
	}
	line := &accessLogLine{LoggerInterface: f.Logger}
	formatter := middleware.DefaultLogFormatter{Logger: line, NoColor: f.NoColor}
	return &accessLogEntry{LogEntry: formatter.NewLogEntry(&redacted), ctx: r.Context(), line: line}
}

// clientGone marks a server error whose client had left by the time the handler
// ended. Most of these only fail because the departure cancelled their calls,
// but not all, so the line keeps the real status.
const clientGone = " client_gone=true"

type accessLogEntry struct {
	middleware.LogEntry
	ctx  context.Context
	line *accessLogLine
}

func (entry *accessLogEntry) Write(status, bytes int, header http.Header, elapsed time.Duration, extra any) {
	if status >= http.StatusInternalServerError && errors.Is(entry.ctx.Err(), context.Canceled) {
		entry.line.suffix = clientGone
	}
	entry.LogEntry.Write(status, bytes, header, elapsed, extra)
}

// accessLogLine appends suffix to the one line chi prints for a request.
type accessLogLine struct {
	middleware.LoggerInterface
	suffix string
}

func (line *accessLogLine) Print(v ...any) {
	line.LoggerInterface.Print(append(v, line.suffix)...)
}

// AccessLogger replaces middleware.Logger.
func AccessLogger() func(http.Handler) http.Handler {
	return middleware.RequestLogger(NewAccessLogFormatter())
}
