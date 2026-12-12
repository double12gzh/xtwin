// Package response provides unified JSON output formatting for XTwin CLI commands,
// enriching top-level objects with structured error codes, hints, and X-Request-Id.
package response

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

type rendererCtxKey struct{}

// Renderer formats normalized CLI response payloads into an alternative presentation
// (such as human-readable terminal tables) when attached to a command context.
type Renderer interface {
	RenderOK(w io.Writer, payload map[string]any) error
	RenderJSON(w io.Writer, payload any) error
	RenderFail(w io.Writer, payload map[string]any) error
}

// WithRenderer attaches an optional response Renderer to ctx.
func WithRenderer(ctx context.Context, r Renderer) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, rendererCtxKey{}, r)
}

// RendererFromContext returns the Renderer attached to ctx, or nil if unset.
func RendererFromContext(ctx context.Context) Renderer {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(rendererCtxKey{}).(Renderer)
	return r
}

// OK emits a successful JSON object to os.Stdout.
func OK(ctx context.Context, fields map[string]any) error {
	return WriteOK(ctx, os.Stdout, fields)
}

// WriteOK writes a successful JSON object to w with ok=true, code=0, and request_id.
func WriteOK(ctx context.Context, w io.Writer, fields map[string]any) error {
	out := make(map[string]any, len(fields)+3)
	for k, v := range fields {
		out[k] = v
	}
	if _, exists := out["ok"]; !exists {
		out["ok"] = true
	}
	if _, exists := out["code"]; !exists {
		out["code"] = errcode.OK.Code
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		if _, exists := out["request_id"]; !exists {
			out["request_id"] = reqID
		}
	}
	if r := RendererFromContext(ctx); r != nil {
		return r.RenderOK(w, out)
	}
	return writeIndentedJSON(w, out)
}

// JSON emits an arbitrary JSON payload to os.Stdout, enriching object payloads with code and request_id.
func JSON(ctx context.Context, payload any) error {
	return WriteJSON(ctx, os.Stdout, payload)
}

// WriteJSON writes an arbitrary JSON payload to w.
func WriteJSON(ctx context.Context, w io.Writer, payload any) error {
	if out, ok := toObjectMap(payload); ok {
		if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
			if _, exists := out["request_id"]; !exists {
				out["request_id"] = reqID
			}
		}
		if _, hasCode := out["code"]; !hasCode {
			if okVal, isBool := out["ok"].(bool); isBool && okVal {
				out["code"] = errcode.OK.Code
			}
		}
		if r := RendererFromContext(ctx); r != nil {
			return r.RenderJSON(w, out)
		}
		return writeIndentedJSON(w, out)
	}
	if r := RendererFromContext(ctx); r != nil {
		return r.RenderJSON(w, payload)
	}
	return writeIndentedJSON(w, payload)
}

func toObjectMap(payload any) (map[string]any, bool) {
	if payload == nil {
		return nil, false
	}
	if m, ok := payload.(map[string]any); ok {
		out := make(map[string]any, len(m)+2)
		for k, v := range m {
			out[k] = v
		}
		return out, true
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil || out == nil {
		return nil, false
	}
	return out, true
}

// Fail emits a structured JSON error payload to os.Stdout.
func Fail(ctx context.Context, err error) error {
	return WriteFail(ctx, os.Stdout, err)
}

// WriteFail writes a structured JSON error payload to w with ok=false, code, error, optional hint, and request_id.
func WriteFail(ctx context.Context, w io.Writer, err error) error {
	code := errcode.ErrInternal.Code
	category := errcode.ErrInternal.Category
	msg := errcode.ErrInternal.Msg
	hint := ""
	if err != nil {
		msg = logger.RedactSecrets(err.Error())
		var ec *errcode.ErrCode
		if errors.As(err, &ec) && ec != nil {
			code = ec.Code
			if ec.Category != "" {
				category = ec.Category
			}
			if ec.Msg != "" {
				msg = logger.RedactSecrets(ec.Msg)
			}
			hint = ec.ActionHint
		}
	}
	out := map[string]any{
		"ok":       false,
		"code":     code,
		"category": category,
		"error":    msg,
	}
	if hint != "" {
		out["action_hint"] = hint
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		out["request_id"] = reqID
	}
	if r := RendererFromContext(ctx); r != nil {
		return r.RenderFail(w, out)
	}
	return writeIndentedJSON(w, out)
}

func writeIndentedJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
