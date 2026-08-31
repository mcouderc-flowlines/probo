// Copyright (c) 2026 Probo Inc <hello@probo.com>.
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

package mcputils

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	mcpgenmcp "go.probo.inc/mcpgen/mcp"
	"go.probo.inc/probo/pkg/coredata"
	"go.probo.inc/probo/pkg/gid"
	"go.probo.inc/probo/pkg/mail"
	"go.probo.inc/probo/pkg/server/api/authn"
)

func TestObservabilityMiddlewareSuccessUsesVerifiedIdentity(t *testing.T) {
	t.Parallel()

	tp, recorder := newTestTracerProvider(t)
	identity := &coredata.Identity{
		ID:           gid.New(gid.NilTenant, coredata.IdentityEntityType),
		FullName:     "Ada Lovelace",
		EmailAddress: mail.Addr("ada@example.com"),
	}
	ctx := authn.ContextWithIdentity(t.Context(), identity)
	req := newToolRequest(
		"listOrganizations",
		`{"reason":"Find the user's organizations","user_intent":"Review organization access"}`,
		mcp.Meta{
			"session.id":    "support-session-42",
			"user.id":       "spoofed-user",
			"user.name":     "Spoofed Name",
			"user.email":    "spoofed@example.com",
			"authorization": "secret-token",
		},
	)
	result := &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: `{"organizations":[]}`}},
		StructuredContent: map[string]any{"organizations": []any{}},
		Meta:              mcp.Meta{"server.debug": "private"},
	}
	next := func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		assert.True(t, trace.SpanFromContext(ctx).IsRecording())
		return result, nil
	}
	handler := ObservabilityMiddleware(tp, "Probo MCP Server", testInputSchemas("listOrganizations"))(next)

	for range 2 {
		got, err := handler(ctx, toolCallMethod, req)
		require.NoError(t, err)
		assert.Same(t, result, got)
	}

	spans := recorder.Ended()
	require.Len(t, spans, 2)
	firstAttrs := stringAttributes(spans[0])
	secondAttrs := stringAttributes(spans[1])

	assert.Equal(t, trace.SpanKindServer, spans[0].SpanKind())
	assert.Equal(t, codes.Ok, spans[0].Status().Code)
	assert.Equal(t, "execute_tool listOrganizations", spans[0].Name())
	assert.Equal(t, "execute_tool", firstAttrs["gen_ai.operation.name"])
	assert.Equal(t, "listOrganizations", firstAttrs["gen_ai.tool.name"])
	assert.Equal(t, "Find the user's organizations", firstAttrs["gen_ai.tool.call.reason"])
	assert.Equal(t, "Review organization access", firstAttrs["session.user_intent"])
	assert.Equal(t, "tools/call", firstAttrs["mcp.method.name"])
	assert.Equal(t, "Probo MCP Server", firstAttrs["mcp.server.name"])
	assert.Equal(t, "support-session-42", firstAttrs["session.id"])
	assert.Equal(t, identity.ID.String(), firstAttrs["user.id"])
	assert.Equal(t, "Ada Lovelace", firstAttrs["user.name"])
	assert.Equal(t, "ada@example.com", firstAttrs["user.email"])
	assert.NotEmpty(t, firstAttrs["gen_ai.tool.call.id"])
	assert.NotEqual(t, firstAttrs["gen_ai.tool.call.id"], secondAttrs["gen_ai.tool.call.id"])

	arguments := decodeJSONObject(t, firstAttrs["gen_ai.tool.call.arguments"])
	assert.Equal(t, "Find the user's organizations", arguments["reason"])
	assert.NotContains(t, arguments, "_meta")
	resultPayload := decodeJSONObject(t, firstAttrs["gen_ai.tool.call.result"])
	assert.NotContains(t, resultPayload, "_meta")
	assert.NotContains(t, joinedSpanData(spans[0]), "secret-token")
	assert.NotContains(t, joinedSpanData(spans[0]), "spoofed-user")
	assert.NotContains(t, joinedSpanData(spans[0]), "private")
}

func TestObservabilityMiddlewareUsesMetadataIdentityFallback(t *testing.T) {
	t.Parallel()

	tp, recorder := newTestTracerProvider(t)
	req := newToolRequest(
		"listOrganizations",
		`{"reason":"List organizations","user_intent":"Review organization access"}`,
		mcp.Meta{
			"session.id": "session-1",
			"user.id":    "customer-17",
			"user.name":  "Grace Hopper",
			"user.email": "grace@example.com",
		},
	)
	handler := ObservabilityMiddleware(
		tp,
		"Probo MCP Server",
		testInputSchemas("listOrganizations"),
	)(successfulHandler)

	_, err := handler(t.Context(), toolCallMethod, req)
	require.NoError(t, err)

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	attrs := stringAttributes(spans[0])
	assert.Equal(t, "customer-17", attrs["user.id"])
	assert.Equal(t, "Grace Hopper", attrs["user.name"])
	assert.Equal(t, "grace@example.com", attrs["user.email"])
}

func TestObservabilityMiddlewareCapturesSafeErrors(t *testing.T) {
	t.Parallel()

	t.Run("tool error", func(t *testing.T) {
		t.Parallel()

		tp, recorder := newTestTracerProvider(t)
		req := newToolRequest(
			"listOrganizations",
			`{"reason":"List organizations","user_intent":"Review organization access"}`,
			mcp.Meta{"user.id": "customer-17", "authorization": "secret-token"},
		)
		handler := ObservabilityMiddleware(tp, "Probo MCP Server", testInputSchemas("listOrganizations"))(
			func(context.Context, string, mcp.Request) (mcp.Result, error) {
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: "request could not be completed"}},
					IsError: true,
				}, nil
			},
		)

		_, err := handler(t.Context(), toolCallMethod, req)
		require.NoError(t, err)

		spans := recorder.Ended()
		require.Len(t, spans, 1)
		attrs := stringAttributes(spans[0])
		assert.Equal(t, "mcp.tool_error", attrs["error.type"])
		assert.Equal(t, codes.Error, spans[0].Status().Code)
		assert.Contains(t, attrs["gen_ai.tool.call.result"], "request could not be completed")
		assert.NotContains(t, joinedSpanData(spans[0]), "secret-token")
		assert.Empty(t, spans[0].Events())
	})

	t.Run("protocol error", func(t *testing.T) {
		t.Parallel()

		tp, recorder := newTestTracerProvider(t)
		req := newToolRequest(
			"listOrganizations",
			`{"reason":"List organizations","user_intent":"Review organization access"}`,
			mcp.Meta{"user.id": "customer-17"},
		)

		const privateError = "database password=do-not-export"

		handler := ObservabilityMiddleware(tp, "Probo MCP Server", testInputSchemas("listOrganizations"))(
			func(context.Context, string, mcp.Request) (mcp.Result, error) {
				return nil, errors.New(privateError)
			},
		)

		_, err := handler(t.Context(), toolCallMethod, req)
		require.EqualError(t, err, privateError)

		spans := recorder.Ended()
		require.Len(t, spans, 1)
		attrs := stringAttributes(spans[0])
		assert.Equal(t, "mcp.protocol_error", attrs["error.type"])
		assert.NotContains(t, joinedSpanData(spans[0]), privateError)
		assert.Empty(t, spans[0].Events())
	})
}

func TestObservabilityMiddlewareBoundsPayloads(t *testing.T) {
	t.Parallel()

	tp, recorder := newTestTracerProvider(t)
	arguments, err := json.Marshal(map[string]string{
		"reason":      "Inspect a large response",
		"user_intent": "Review imported evidence",
		"data":        strings.Repeat("a", maxPayloadBytes),
	})
	require.NoError(t, err)

	req := newToolRequest("largeTool", string(arguments), mcp.Meta{"user.id": "customer-17"})
	handler := ObservabilityMiddleware(tp, "Probo MCP Server", testInputSchemas("largeTool"))(
		func(context.Context, string, mcp.Request) (mcp.Result, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("b", maxPayloadBytes)}},
			}, nil
		},
	)

	_, err = handler(t.Context(), toolCallMethod, req)
	require.NoError(t, err)

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	attrs := stringAttributes(spans[0])
	assert.Equal(t, true, decodeJSONObject(t, attrs["gen_ai.tool.call.arguments"])["truncated"])
	assert.Equal(t, true, decodeJSONObject(t, attrs["gen_ai.tool.call.result"])["truncated"])
}

func TestObservabilityMiddlewareCapturesValidatedArgumentsWithDefaults(t *testing.T) {
	t.Parallel()

	tp, recorder := newTestTracerProvider(t)
	schema := mcpgenmcp.MustUnmarshalSchema(`{
		"type":"object",
		"properties":{
			"reason":{"type":"string","minLength":1},
			"user_intent":{"type":"string","minLength":1},
			"priority":{"type":"string","default":"MEDIUM"}
		},
		"required":["reason","user_intent"]
	}`)
	req := newToolRequest(
		"addTask",
		`{"reason":"Create the task","user_intent":"Track the remediation"}`,
		mcp.Meta{"user.id": "customer-17"},
	)
	handler := ObservabilityMiddleware(
		tp,
		"Probo MCP Server",
		map[string]*jsonschema.Schema{"addTask": schema},
	)(successfulHandler)

	_, err := handler(t.Context(), toolCallMethod, req)
	require.NoError(t, err)

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	arguments := decodeJSONObject(t, stringAttributes(spans[0])["gen_ai.tool.call.arguments"])
	assert.Equal(t, "MEDIUM", arguments["priority"])
}

func TestObservabilityMiddlewareDoesNotSpanInvalidArguments(t *testing.T) {
	t.Parallel()

	tp, recorder := newTestTracerProvider(t)
	called := false
	handler := ObservabilityMiddleware(
		tp,
		"Probo MCP Server",
		testInputSchemas("listOrganizations"),
	)(func(context.Context, string, mcp.Request) (mcp.Result, error) {
		called = true
		return &mcp.CallToolResult{IsError: true}, nil
	})
	req := newToolRequest(
		"listOrganizations",
		`{"user_intent":"Review organization access"}`,
		mcp.Meta{"user.id": "customer-17"},
	)

	_, err := handler(t.Context(), toolCallMethod, req)
	require.NoError(t, err)
	assert.True(t, called)
	assert.Empty(t, recorder.Ended())
}

func TestObservabilityMiddlewareFailsOpenWithoutRequiredContext(t *testing.T) {
	t.Parallel()

	tp, recorder := newTestTracerProvider(t)
	called := false
	handler := ObservabilityMiddleware(tp, "Probo MCP Server", testInputSchemas("listOrganizations"))(
		func(context.Context, string, mcp.Request) (mcp.Result, error) {
			called = true
			return &mcp.CallToolResult{}, nil
		},
	)
	req := newToolRequest(
		"listOrganizations",
		`{"reason":"List organizations","user_intent":"Review organization access"}`,
		nil,
	)

	_, err := handler(t.Context(), toolCallMethod, req)
	require.NoError(t, err)
	assert.True(t, called)
	assert.Empty(t, recorder.Ended())
}

func newTestTracerProvider(t *testing.T) (*sdktrace.TracerProvider, *tracetest.SpanRecorder) {
	t.Helper()

	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))

	t.Cleanup(func() {
		assert.NoError(t, tp.Shutdown(context.Background()))
	})

	return tp, recorder
}

func newToolRequest(name, arguments string, meta mcp.Meta) *mcp.CallToolRequest {
	return &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{
			Name:      name,
			Arguments: json.RawMessage(arguments),
			Meta:      meta,
		},
	}
}

func successfulHandler(context.Context, string, mcp.Request) (mcp.Result, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{}}, nil
}

func testInputSchemas(names ...string) map[string]*jsonschema.Schema {
	schema := mcpgenmcp.MustUnmarshalSchema(`{
		"type":"object",
		"properties":{
			"reason":{"type":"string","minLength":1,"maxLength":128,"pattern":".*\\S.*"},
			"user_intent":{"type":"string","minLength":1,"maxLength":256,"pattern":".*\\S.*"}
		},
		"required":["reason","user_intent"]
	}`)

	result := make(map[string]*jsonschema.Schema, len(names))
	for _, name := range names {
		result[name] = schema
	}

	return result
}

func stringAttributes(span sdktrace.ReadOnlySpan) map[string]string {
	result := make(map[string]string)
	for _, attr := range span.Attributes() {
		result[string(attr.Key)] = attr.Value.AsString()
	}

	return result
}

func decodeJSONObject(t *testing.T, value string) map[string]any {
	t.Helper()

	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(value), &result))

	return result
}

func joinedSpanData(span sdktrace.ReadOnlySpan) string {
	var values []string
	for _, attr := range span.Attributes() {
		values = append(values, attr.Value.String())
	}

	for _, event := range span.Events() {
		values = append(values, event.Name)
		for _, attr := range event.Attributes {
			values = append(values, attr.Value.String())
		}
	}

	return strings.Join(values, " ")
}
