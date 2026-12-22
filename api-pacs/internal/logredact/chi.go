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
	return &accessLogEntry{LogEntry: f.DefaultLogFormatter.NewLogEntry(&redacted), ctx: r.Context()}
}

// statusClientClosedRequest is nginx's status for a client that left before
// the answer.
const statusClientClosedRequest = 499

type accessLogEntry struct {
	middleware.LogEntry
	ctx context.Context
}

// Write logs a server error as 499 when the client left before the answer: its
// own departure cancelled the calls the handler was waiting for.
func (entry *accessLogEntry) Write(status, bytes int, header http.Header, elapsed time.Duration, extra any) {
	if status >= http.StatusInternalServerError && errors.Is(entry.ctx.Err(), context.Canceled) {
		status = statusClientClosedRequest
	}
	entry.LogEntry.Write(status, bytes, header, elapsed, extra)
}

// AccessLogger replaces middleware.Logger.
func AccessLogger() func(http.Handler) http.Handler {
	return middleware.RequestLogger(NewAccessLogFormatter())
}
