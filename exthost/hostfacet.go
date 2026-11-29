package exthost

import (
	"context"
	"log/slog"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"

	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
)

// hostFacet is rookery.exthost: what the host tells Go. Its shapes are
// those of host/test/host.test.ts and the host's calls in host/src/ext.ts.
func (h *Host) hostFacet() *node.Facet {
	b := node.NewFacet(HostFacet, "1.0.0")
	entry := b.Struct("LogEntry", node.Field("plugin", node.String), node.Field("level", node.String),
		node.Field("message", node.String))
	progress := b.Struct("JobProgress", node.Field("token", node.String), node.Field("done", node.Uint),
		node.OptionalField("total", node.Uint), node.OptionalField("note", node.String))
	jlog := b.Struct("JobLog", node.Field("token", node.String), node.Field("level", node.String),
		node.Field("text", node.String))
	exited := b.Struct("Exited", node.Field("plugin", node.String), node.Field("message", node.String))
	s := b.Service("ExtHost")
	var t *sval.Types
	in := func(call *session.ServerCall, typ string) (map[string]any, error) {
		v, err := call.Input()
		if err != nil {
			return nil, err
		}
		return t.Fields(typ, v)
	}
	s.Notification("log", entry, func(_ context.Context, call *session.ServerCall) error {
		m, err := in(call, "LogEntry")
		if err != nil {
			return err
		}
		lvl := slog.LevelInfo
		switch sval.String(m, "level") {
		case "debug":
			lvl = slog.LevelDebug
		case "warn":
			lvl = slog.LevelWarn
		case "error":
			lvl = slog.LevelError
		}
		h.log.Log(context.Background(), lvl, sval.String(m, "message"), "plugin", sval.String(m, "plugin"))
		return nil
	})
	job := func(m map[string]any) (api.JobRun, error) {
		g, ok := h.tokens.Resolve(sval.String(m, "token"))
		if !ok || g.Job == nil {
			return nil, session.Errorf(status.PermissionDenied, "the token is no job's")
		}
		return g.Job, nil
	}
	s.Method("jobProgress", progress, node.Unit, func(ctx context.Context, call *session.ServerCall) (any, error) {
		m, err := in(call, "JobProgress")
		if err != nil {
			return nil, err
		}
		run, err := job(m)
		if err != nil {
			return nil, err
		}
		return nil, run.Progress(ctx, api.Progress{Done: sval.Uint(m, "done"), Total: sval.Uint(m, "total"),
			Note: sval.String(m, "note")})
	})
	s.Method("jobLog", jlog, node.Unit, func(ctx context.Context, call *session.ServerCall) (any, error) {
		m, err := in(call, "JobLog")
		if err != nil {
			return nil, err
		}
		run, err := job(m)
		if err != nil {
			return nil, err
		}
		return nil, run.Log(ctx, api.LogLine{Level: sval.String(m, "level"), Text: sval.String(m, "text")})
	})
	s.Notification("exited", exited, func(_ context.Context, call *session.ServerCall) error {
		m, err := in(call, "Exited")
		if err != nil {
			return err
		}
		plugin := sval.String(m, "plugin")
		h.log.Warn("a plugin's host half ended", "plugin", plugin, "message", sval.String(m, "message"))
		h.tokens.RevokePlugin(plugin)
		if h.o.OnExited != nil {
			h.o.OnExited(plugin, sval.String(m, "message"))
		}
		return nil
	})
	f := b.MustBuild()
	t = sval.New(&f.Def)
	return f
}
