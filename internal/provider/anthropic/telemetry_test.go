package anthropic

import (
	"sync/atomic"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/embedded"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/provider"
)

// countingProvider counts the tracers asked of it; the SDK asks for one for every span it starts.
type countingProvider struct {
	embedded.TracerProvider
	tracers atomic.Int32
}

func (p *countingProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	p.tracers.Add(1)
	return noop.NewTracerProvider().Tracer(name, opts...)
}

// Spans can carry the conversation, so the client must not create any, even when the process has an
// OpenTelemetry provider registered or the environment asks for content in spans.
func TestNoTelemetry(t *testing.T) {
	counting := &countingProvider{}
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(counting)
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	t.Setenv("ANTHROPIC_OPEN_TELEMETRY", "true")
	t.Setenv("ANTHROPIC_OPEN_TELEMETRY_TRACES_CONTENT_MODE", "content")

	response := sse(messageStart("m"), textBlock(0, "hi"), messageDelta("end_turn", nil), messageStop())
	request := provider.Request{Messages: []chat.Message{userMsg("hello")}}

	f, c := newFake(t, response)
	if r := collect(t, c, request); r.err != nil {
		t.Fatal(r.err)
	}
	if n := counting.tracers.Load(); n != 0 {
		t.Errorf("the client asked for %d tracers; want none", n)
	}
	if h := f.headers[0].Get("traceparent"); h != "" {
		t.Errorf("the request carries trace context %q", h)
	}

	// The check above must be able to fail: with tracing turned back on, the same request is traced.
	_, c = newFake(t, response)
	c.opts.ClientOptions = append(c.opts.ClientOptions, option.WithOpenTelemetryTraces(true))
	c = New("", c.opts)
	if r := collect(t, c, request); r.err != nil {
		t.Fatal(r.err)
	}
	if counting.tracers.Load() == 0 {
		t.Error("with tracing on, the client asked for no tracer; the test no longer detects spans")
	}
}
