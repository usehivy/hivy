package sentry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	sentrygo "github.com/getsentry/sentry-go"

	"github.com/usehivy/hivy/internal/config"
)

func withTestSentry(t *testing.T) {
	t.Helper()
	if err := sentrygo.Init(sentrygo.ClientOptions{
		Dsn:              "",
		Transport:        &nullTransport{},
		EnableTracing:    true,
		TracesSampleRate: 1.0,
	}); err != nil {
		t.Fatalf("sentry init: %v", err)
	}
	prev := initialized.Load()
	initialized.Store(true)
	t.Cleanup(func() { initialized.Store(prev) })
}

type nullTransport struct{}

func (*nullTransport) Configure(sentrygo.ClientOptions)      {}
func (*nullTransport) SendEvent(*sentrygo.Event)             {}
func (*nullTransport) SendEvents([]*sentrygo.Event)          {}
func (*nullTransport) Flush(time.Duration) bool              { return true }
func (*nullTransport) FlushWithContext(context.Context) bool { return true }
func (*nullTransport) Close()                                {}

type captureTransport struct {
	event atomic.Pointer[sentrygo.Event]
}

func (*captureTransport) Configure(sentrygo.ClientOptions)      {}
func (t *captureTransport) SendEvent(event *sentrygo.Event)     { t.event.Store(event) }
func (*captureTransport) SendEvents([]*sentrygo.Event)          {}
func (*captureTransport) Flush(time.Duration) bool              { return true }
func (*captureTransport) FlushWithContext(context.Context) bool { return true }
func (*captureTransport) Close()                                {}

type testUserKey struct{}
type testOrgKey struct{}

func TestSentryClientOptions_WiresTracingFromConfig(t *testing.T) {
	cfg := &config.Config{
		SentryDSN:              "https://public@example.com/1",
		SentryTracesSampleRate: 0.25,
	}

	options := sentryClientOptions(cfg, "production", "release-abc", "host-xyz")

	if !options.EnableTracing {
		t.Fatal("EnableTracing = false, want true when TracesSampleRate > 0")
	}
	if options.TracesSampleRate != 0.25 {
		t.Fatalf("TracesSampleRate = %v, want 0.25", options.TracesSampleRate)
	}
	if !options.DisableClientReports {
		t.Fatal("DisableClientReports = false, want true")
	}
	if options.Dsn != cfg.SentryDSN {
		t.Fatalf("Dsn = %q, want %q", options.Dsn, cfg.SentryDSN)
	}
}

func TestSentryClientOptions_DisablesTracingWhenSampleRateZero(t *testing.T) {
	cfg := &config.Config{
		SentryDSN:              "https://public@example.com/1",
		SentryTracesSampleRate: 0,
	}

	options := sentryClientOptions(cfg, "production", "release-abc", "host-xyz")

	if options.EnableTracing {
		t.Fatal("EnableTracing = true, want false when TracesSampleRate == 0")
	}
	if options.TracesSampleRate != 0 {
		t.Fatalf("TracesSampleRate = %v, want 0", options.TracesSampleRate)
	}
}

func TestMiddleware_AppliesUserAndOrg(t *testing.T) {
	withTestSentry(t)

	SetUserExtractor(func(ctx context.Context) string {
		v, _ := ctx.Value(testUserKey{}).(string)
		return v
	})
	SetOrgExtractor(func(ctx context.Context) string {
		v, _ := ctx.Value(testOrgKey{}).(string)
		return v
	})

	var captured atomic.Pointer[sentrygo.Event]
	handler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		hub := sentrygo.GetHubFromContext(r.Context())
		if hub == nil {
			t.Fatal("expected hub on request context")
		}
		hub.WithScope(func(scope *sentrygo.Scope) {
			ev := sentrygo.NewEvent()
			scope.ApplyToEvent(ev, nil, hub.Client())
			captured.Store(ev)
		})
	})

	wrapped := Middleware()(handler)

	ctx := context.WithValue(context.Background(), testUserKey{}, "user-abc")
	ctx = context.WithValue(ctx, testOrgKey{}, "org-xyz")
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	wrapped.ServeHTTP(httptest.NewRecorder(), req)

	ev := captured.Load()
	if ev == nil {
		t.Fatal("expected event captured")
	}
	if ev.User.ID != "user-abc" {
		t.Fatalf("user.id = %q, want user-abc", ev.User.ID)
	}
	if ev.Tags["org_id"] != "org-xyz" {
		t.Fatalf("tag org_id = %q, want org-xyz", ev.Tags["org_id"])
	}
}

func TestMiddleware_OrgOnlyRequest(t *testing.T) {
	withTestSentry(t)

	SetUserExtractor(func(context.Context) string { return "" })
	SetOrgExtractor(func(ctx context.Context) string {
		v, _ := ctx.Value(testOrgKey{}).(string)
		return v
	})

	var captured atomic.Pointer[sentrygo.Event]
	handler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		hub := sentrygo.GetHubFromContext(r.Context())
		hub.WithScope(func(scope *sentrygo.Scope) {
			ev := sentrygo.NewEvent()
			scope.ApplyToEvent(ev, nil, hub.Client())
			captured.Store(ev)
		})
	})

	wrapped := Middleware()(handler)
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(
		context.WithValue(context.Background(), testOrgKey{}, "org-only"),
	)
	wrapped.ServeHTTP(httptest.NewRecorder(), req)

	ev := captured.Load()
	if ev == nil {
		t.Fatal("expected event captured")
	}
	if ev.User.ID != "" {
		t.Fatalf("user.id = %q, want empty", ev.User.ID)
	}
	if ev.Tags["org_id"] != "org-only" {
		t.Fatalf("tag org_id = %q, want org-only", ev.Tags["org_id"])
	}
}

func TestCapture5xxResponses_CapturesUnhandledServerResponse(t *testing.T) {
	transport := &captureTransport{}
	if err := sentrygo.Init(sentrygo.ClientOptions{
		Dsn:       "",
		Transport: transport,
	}); err != nil {
		t.Fatalf("sentry init: %v", err)
	}
	prev := initialized.Load()
	initialized.Store(true)
	t.Cleanup(func() { initialized.Store(prev) })

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	req := httptest.NewRequest(http.MethodPatch, "/v1/agents/agent/repositories", nil)
	Middleware()(Capture5xxResponses()(handler)).ServeHTTP(httptest.NewRecorder(), req)

	ev := transport.event.Load()
	if ev == nil {
		t.Fatal("expected Sentry event for 5xx response")
	}
	if ev.Tags["http.status_code"] != "500" {
		t.Fatalf("http.status_code tag = %q, want 500", ev.Tags["http.status_code"])
	}
	if ev.Tags["http.route"] != "/v1/agents/agent/repositories" {
		t.Fatalf("http.route tag = %q", ev.Tags["http.route"])
	}
}

func TestScrubSensitiveQueryParams_ScrubbsTokenAndKey(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "token param is scrubbed",
			input: "https://api.usehivy.test/v1/agents/abc/sessions/def/streams/ghi?token=supersecret",
			want:  "https://api.usehivy.test/v1/agents/abc/sessions/def/streams/ghi?token=%5BFiltered%5D",
		},
		{
			name:  "key param is scrubbed",
			input: "https://api.usehivy.test/v1/proxy?key=AIzaSySecretKey",
			want:  "https://api.usehivy.test/v1/proxy?key=%5BFiltered%5D",
		},
		{
			name:  "non-sensitive params preserved",
			input: "https://api.usehivy.test/v1/sessions?page=2",
			want:  "https://api.usehivy.test/v1/sessions?page=2",
		},
		{
			name:  "empty url unchanged",
			input: "",
			want:  "",
		},
		{
			name:  "no query string unchanged",
			input: "https://api.usehivy.test/v1/sessions",
			want:  "https://api.usehivy.test/v1/sessions",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := scrubSensitiveQueryParams(tc.input); got != tc.want {
				t.Fatalf("scrubSensitiveQueryParams(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestBeforeSend_ScrubbsRequestURL(t *testing.T) {
	event := &sentrygo.Event{
		Request: &sentrygo.Request{
			URL:         "https://api.usehivy.test/stream?token=secret123",
			QueryString: "token=secret123",
		},
	}
	result := beforeSend(event, nil)
	if result == nil {
		t.Fatal("beforeSend returned nil")
	}
	if result.Request.URL == "https://api.usehivy.test/stream?token=secret123" {
		t.Fatalf("URL was not scrubbed: %q", result.Request.URL)
	}
	if result.Request.QueryString == "token=secret123" {
		t.Fatalf("QueryString was not scrubbed: %q", result.Request.QueryString)
	}
}

func TestBeforeSend_DropsErrAbortHandlerRecovery(t *testing.T) {
	event := sentrygo.NewEvent()
	got := beforeSend(event, &sentrygo.EventHint{RecoveredException: http.ErrAbortHandler})
	if got != nil {
		t.Fatal("beforeSend kept an http.ErrAbortHandler recovery, want nil")
	}
}

func TestBeforeSend_KeepsRealPanic(t *testing.T) {
	event := sentrygo.NewEvent()
	got := beforeSend(event, &sentrygo.EventHint{RecoveredException: "boom"})
	if got != event {
		t.Fatal("beforeSend dropped a real panic, want the event")
	}
}

func TestMiddleware_DoesNotReportErrAbortHandler(t *testing.T) {
	transport := &captureTransport{}
	installTestSentry(t, transport)

	handler := Middleware()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))

	func() {
		defer func() {
			if recovered := recover(); recovered != http.ErrAbortHandler {
				t.Fatalf("recovered = %v, want http.ErrAbortHandler", recovered)
			}
		}()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/proxy", nil))
	}()

	if transport.event.Load() != nil {
		t.Fatal("Middleware reported http.ErrAbortHandler to Sentry")
	}
}

func TestMiddleware_StillReportsRealPanic(t *testing.T) {
	transport := &captureTransport{}
	installTestSentry(t, transport)

	handler := Middleware()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))

	func() {
		defer func() {
			if recovered := recover(); recovered != "boom" {
				t.Fatalf("recovered = %v, want boom", recovered)
			}
		}()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/proxy", nil))
	}()

	if transport.event.Load() == nil {
		t.Fatal("Middleware dropped a real panic")
	}
}

func installTestSentry(t *testing.T, transport sentrygo.Transport) {
	t.Helper()
	if err := sentrygo.Init(sentrygo.ClientOptions{
		Dsn:        "",
		Transport:  transport,
		BeforeSend: beforeSend,
	}); err != nil {
		t.Fatalf("sentry init: %v", err)
	}
	prev := initialized.Load()
	initialized.Store(true)
	t.Cleanup(func() { initialized.Store(prev) })
}

func TestBeforeSend_NilEventPassesThrough(t *testing.T) {
	if result := beforeSend(nil, nil); result != nil {
		t.Fatalf("expected nil for nil event, got %v", result)
	}
}
