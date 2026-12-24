package main

// Traces that are not weft runs, sent the way any OpenTelemetry app
// sends them.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/weftbase/weftbase/examples/demo/shop"
)

// sendStockTraces posts three traces as a plain OpenTelemetry app
// would, OTLP/JSON over HTTP with no weft attribute anywhere: a GenAI
// agent of another framework (Weftbase derives a run from it), a bare
// model call from a batch job (a GenAI trace that is no run) and an
// ordinary web request.
func sendStockTraces(ctx context.Context, speed shop.Speed, base, key string) error {
	now := time.Now()
	// They ended just now: ms runs from 0 to 4000, scaled like every other
	// delay, but never to nothing (their spans keep their order).
	ago := func(ms int) time.Duration {
		return time.Duration(float64(4000-ms) * float64(time.Millisecond) * max(float64(speed), 0.01))
	}
	at := func(ms int) string { return fmt.Sprint(now.Add(-ago(ms)).UnixNano()) }
	str := func(k, v string) map[string]any {
		return map[string]any{"key": k, "value": map[string]any{"stringValue": v}}
	}
	num := func(k string, v int) map[string]any {
		return map[string]any{"key": k, "value": map[string]any{"intValue": fmt.Sprint(v)}}
	}
	span := func(trace, id, parent, name string, kind, from, to int, attrs ...map[string]any) map[string]any {
		s := map[string]any{"traceId": trace, "spanId": id, "name": name, "kind": kind,
			"startTimeUnixNano": at(from), "endTimeUnixNano": at(to), "attributes": attrs}
		if parent != "" {
			s["parentSpanId"] = parent
		}
		return s
	}
	id := func(seed string, n int) string {
		sum := sha256.Sum256([]byte(seed + now.String()))
		return hex.EncodeToString(sum[:])[:n]
	}
	agentTrace, webTrace, callTrace := id("agent", 32), id("web", 32), id("call", 32)
	resource := func(service string, spans ...map[string]any) map[string]any {
		return map[string]any{
			"resource":   map[string]any{"attributes": []any{str("service.name", service)}},
			"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "opentelemetry.instrumentation"}, "spans": spans}},
		}
	}
	body := map[string]any{"resourceSpans": []any{
		resource("recommender-py",
			span(agentTrace, id("a1", 16), "", "invoke_agent recommender", 1, 0, 2600,
				str("gen_ai.operation.name", "invoke_agent"), str("gen_ai.agent.name", "recommender"), str("gen_ai.provider.name", "openai")),
			span(agentTrace, id("a2", 16), id("a1", 16), "chat gpt-4o-mini", 3, 40, 1100,
				str("gen_ai.operation.name", "chat"), str("gen_ai.provider.name", "openai"), str("gen_ai.request.model", "gpt-4o-mini"),
				str("gen_ai.response.model", "gpt-4o-mini"), num("gen_ai.usage.input_tokens", 820), num("gen_ai.usage.output_tokens", 64)),
			span(agentTrace, id("a3", 16), id("a1", 16), "execute_tool similar_products", 1, 1120, 1700,
				str("gen_ai.operation.name", "execute_tool"), str("gen_ai.tool.name", "similar_products")),
			span(agentTrace, id("a4", 16), id("a1", 16), "chat gpt-4o-mini", 3, 1720, 2580,
				str("gen_ai.operation.name", "chat"), str("gen_ai.provider.name", "openai"), str("gen_ai.request.model", "gpt-4o-mini"),
				str("gen_ai.response.model", "gpt-4o-mini"), num("gen_ai.usage.input_tokens", 1140), num("gen_ai.usage.output_tokens", 92)),
		),
		// A bare model call, under no agent: a GenAI trace that is no run.
		resource("review-digest-job",
			span(callTrace, id("c1", 16), "", "nightly digest", 1, 3500, 3990, str("job.name", "review-digest")),
			span(callTrace, id("c2", 16), id("c1", 16), "chat gpt-4o-mini", 3, 3520, 3980,
				str("gen_ai.operation.name", "chat"), str("gen_ai.provider.name", "openai"), str("gen_ai.request.model", "gpt-4o-mini"),
				num("gen_ai.usage.input_tokens", 2210), num("gen_ai.usage.output_tokens", 180)),
		),
		resource("checkout-web",
			span(webTrace, id("w1", 16), "", "POST /cart/checkout", 2, 2800, 3400,
				str("http.request.method", "POST"), str("url.path", "/cart/checkout"), num("http.response.status_code", 200)),
			span(webTrace, id("w2", 16), id("w1", 16), "SELECT orders", 3, 2840, 2910, str("db.system.name", "postgresql")),
			span(webTrace, id("w3", 16), id("w1", 16), "POST https://payments.example/charges", 3, 2930, 3380,
				str("http.request.method", "POST"), num("http.response.status_code", 201)),
		),
	}}
	return postOTLP(ctx, base, key, "/otlp/v1/traces", body)
}

// postOTLP sends one OTLP/JSON export request.
func postOTLP(ctx context.Context, base, key, path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("POST %s: %s", path, resp.Status)
	}
	return nil
}
