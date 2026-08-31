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
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.gearno.de/crypto/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.probo.inc/probo/pkg/server/api/authn"
)

const (
	toolCallMethod  = "tools/call"
	maxPayloadBytes = 50_000
	maxTextRunes    = 512
)

type toolCallContext struct {
	reason     string
	userIntent string
	userID     string
	userName   string
	userEmail  string
	sessionID  string
}

// ObservabilityMiddleware records one OpenTelemetry server span for each valid
// MCP tool call that has a stable user identity.
func ObservabilityMiddleware(
	tp trace.TracerProvider,
	serverName string,
	inputSchemas map[string]*jsonschema.Schema,
) mcp.Middleware {
	if tp == nil {
		return func(next mcp.MethodHandler) mcp.MethodHandler { return next }
	}

	tracer := tp.Tracer("go.probo.inc/probo/pkg/server/api/mcp")
	resolvedSchemas := resolveInputSchemas(inputSchemas)

	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			callReq, ok := req.(*mcp.CallToolRequest)
			if method != toolCallMethod || !ok || callReq.Params == nil {
				return next(ctx, method, req)
			}

			arguments, ok := validateToolArguments(callReq.Params.Arguments, resolvedSchemas[callReq.Params.Name])
			if !ok {
				return next(ctx, method, req)
			}

			callContext, ok := newToolCallContext(ctx, callReq.Params, arguments)
			if !ok {
				return next(ctx, method, req)
			}

			callID, err := uuid.NewV4()
			if err != nil {
				return next(ctx, method, req)
			}

			attrs := []attribute.KeyValue{
				attribute.String("gen_ai.operation.name", "execute_tool"),
				attribute.String("gen_ai.tool.name", callReq.Params.Name),
				attribute.String("gen_ai.tool.call.id", callID.String()),
				attribute.String("gen_ai.tool.call.reason", callContext.reason),
				attribute.String("session.user_intent", callContext.userIntent),
				attribute.String("gen_ai.tool.call.arguments", boundedJSON(arguments)),
				attribute.String("mcp.method.name", toolCallMethod),
				attribute.String("mcp.server.name", serverName),
				attribute.String("user.id", callContext.userID),
			}
			attrs = appendOptionalAttribute(attrs, "session.id", callContext.sessionID)
			attrs = appendOptionalAttribute(attrs, "user.name", callContext.userName)
			attrs = appendOptionalAttribute(attrs, "user.email", callContext.userEmail)

			ctx, span := tracer.Start(
				ctx,
				"execute_tool "+callReq.Params.Name,
				trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(attrs...),
			)
			defer span.End()

			result, callErr := next(ctx, method, req)
			if callResult, ok := result.(*mcp.CallToolResult); ok {
				span.SetAttributes(attribute.String("gen_ai.tool.call.result", marshalToolResult(callResult)))

				if callResult.IsError {
					span.SetAttributes(attribute.String("error.type", "mcp.tool_error"))
					span.SetStatus(codes.Error, "")
				} else if callErr == nil {
					span.SetStatus(codes.Ok, "")
				}
			}

			if callErr != nil {
				span.SetAttributes(attribute.String("error.type", "mcp.protocol_error"))
				span.SetStatus(codes.Error, "")
			}

			return result, callErr
		}
	}
}

func resolveInputSchemas(inputSchemas map[string]*jsonschema.Schema) map[string]*jsonschema.Resolved {
	result := make(map[string]*jsonschema.Resolved, len(inputSchemas))
	for name, schema := range inputSchemas {
		if schema == nil {
			continue
		}

		resolved, err := schema.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
		if err == nil {
			result[name] = resolved
		}
	}

	return result
}

func validateToolArguments(arguments json.RawMessage, schema *jsonschema.Resolved) (json.RawMessage, bool) {
	if schema == nil {
		return nil, false
	}

	value := make(map[string]any)
	if len(arguments) > 0 {
		if err := json.Unmarshal(arguments, &value); err != nil {
			return nil, false
		}
	}

	if err := schema.ApplyDefaults(&value); err != nil {
		return nil, false
	}

	if err := schema.Validate(value); err != nil {
		return nil, false
	}

	validated, err := json.Marshal(value)

	return validated, err == nil
}

func newToolCallContext(
	ctx context.Context,
	params *mcp.CallToolParamsRaw,
	validatedArguments json.RawMessage,
) (toolCallContext, bool) {
	var arguments map[string]json.RawMessage
	if err := json.Unmarshal(validatedArguments, &arguments); err != nil {
		return toolCallContext{}, false
	}

	reason, reasonOK := rawString(arguments["reason"])

	userIntent, userIntentOK := rawString(arguments["user_intent"])
	if !reasonOK || !userIntentOK {
		return toolCallContext{}, false
	}

	result := toolCallContext{
		reason:     boundedText(reason),
		userIntent: boundedText(userIntent),
		sessionID:  metadataString(params.Meta, "session.id"),
	}

	if identity := authn.IdentityFromContext(ctx); identity != nil {
		result.userID = boundedText(identity.ID.String())
		result.userName = boundedText(identity.FullName)
		result.userEmail = boundedText(identity.EmailAddress.String())
	} else {
		result.userID = metadataString(params.Meta, "user.id")
		result.userName = metadataString(params.Meta, "user.name")
		result.userEmail = metadataString(params.Meta, "user.email")
	}

	return result, result.userID != ""
}

func rawString(raw json.RawMessage) (string, bool) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}

	value = strings.TrimSpace(value)

	return value, value != ""
}

func metadataString(meta mcp.Meta, key string) string {
	value, ok := meta[key].(string)
	if !ok {
		return ""
	}

	return boundedText(value)
}

func boundedText(value string) string {
	value = strings.TrimSpace(value)

	runes := []rune(value)
	if len(runes) > maxTextRunes {
		return string(runes[:maxTextRunes])
	}

	return value
}

func boundedJSON(value json.RawMessage) string {
	if len(value) == 0 {
		return "{}"
	}

	if !json.Valid(value) {
		return `{"capture_error":"invalid_json"}`
	}

	if len(value) > maxPayloadBytes {
		return fmt.Sprintf(`{"truncated":true,"original_size":%d}`, len(value))
	}

	return string(value)
}

func marshalToolResult(result *mcp.CallToolResult) string {
	safeResult := *result
	safeResult.Meta = nil

	data, err := json.Marshal(&safeResult)
	if err != nil {
		return `{"capture_error":"marshal_failed"}`
	}

	return boundedJSON(data)
}

func appendOptionalAttribute(attrs []attribute.KeyValue, key, value string) []attribute.KeyValue {
	if value == "" {
		return attrs
	}

	return append(attrs, attribute.String(key, value))
}
