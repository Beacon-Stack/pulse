package log

import (
	"context"
	"log/slog"
)

// Fields carried by a context are added to every line logged with that
// context (logger.InfoContext(ctx, ...)), however deep in the call. This
// is how lines written by different parts of an app are tied together:
// the API puts request_id there, the scheduler task and run_id, and a
// download its grab_id from the search to the import.
//
// A line logged without a context (logger.Info) carries none of them.

type fieldsKey struct{}

// With returns a context whose log lines also carry the given fields,
// written as for slog: With(ctx, "grab_id", id, "task", "rss_sync").
// Fields already on ctx are kept; a field given again replaces the
// earlier value.
func With(ctx context.Context, args ...any) context.Context {
	if len(args) == 0 {
		return ctx
	}
	var r slog.Record
	r.Add(args...)
	add := make([]slog.Attr, 0, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		add = append(add, a)
		return true
	})

	old := Fields(ctx)
	out := make([]slog.Attr, 0, len(old)+len(add))
	for _, a := range old {
		replaced := false
		for _, b := range add {
			if a.Key == b.Key {
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, a)
		}
	}
	out = append(out, add...)
	return context.WithValue(ctx, fieldsKey{}, out)
}

// Fields returns the fields ctx carries, oldest first.
func Fields(ctx context.Context) []slog.Attr {
	if ctx == nil {
		return nil
	}
	fields, _ := ctx.Value(fieldsKey{}).([]slog.Attr)
	return fields
}

// Detach returns a context that carries ctx's fields and nothing else:
// no deadline, no cancellation. For work started by a request that must
// outlive it (a search run in the background) and should still be
// traceable to it.
func Detach(ctx context.Context) context.Context {
	fields := Fields(ctx)
	if len(fields) == 0 {
		return context.Background()
	}
	return context.WithValue(context.Background(), fieldsKey{}, fields)
}

// Component returns a logger whose lines say which part of the app wrote
// them: Component(logger, "importer"). Each service takes one when it is
// built, so a log can be narrowed to one part without knowing its
// messages.
func Component(logger *slog.Logger, name string) *slog.Logger {
	if logger == nil {
		logger = slog.Default()
	}
	return logger.With(slog.String("component", name))
}

// contextHandler adds the context's fields to each record on its way to
// the real handler.
type contextHandler struct {
	next slog.Handler
}

func (h contextHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h contextHandler) Handle(ctx context.Context, r slog.Record) error {
	if fields := Fields(ctx); len(fields) > 0 {
		r = r.Clone()
		// A field the line sets itself wins over the context's.
		own := make(map[string]bool, r.NumAttrs())
		r.Attrs(func(a slog.Attr) bool {
			own[a.Key] = true
			return true
		})
		for _, f := range fields {
			if !own[f.Key] {
				r.AddAttrs(f)
			}
		}
	}
	return h.next.Handle(ctx, r)
}

func (h contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return contextHandler{next: h.next.WithAttrs(attrs)}
}

func (h contextHandler) WithGroup(name string) slog.Handler {
	return contextHandler{next: h.next.WithGroup(name)}
}
