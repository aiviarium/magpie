package exthost

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/codes"
)

// JobKind is a kind of job a plugin's server half handles (ExtHost.handle).
type JobKind struct {
	Kind        string
	MaxAttempts int           // 0: the default
	Timeout     time.Duration // 0: the default
}

// Alter is a change to a plugin's collection an upgrade's migrateData
// asks for (ExtHost.alter), as data.Step.
type Alter struct {
	Op, Collection, From, To, Field string
}

// hostFacet is rookery.exthost@1: what the host tells Go. Who a call is
// for is its token: the plugin's, or a job attempt's for jobProgress and
// jobLog.
func (h *Host) hostFacet() (*node.Facet, error) {
	t := sval.New(conform.Facet(interfaces.ExtHost, HostFacet))
	in := func(call *session.ServerCall, typ string) (map[string]any, error) {
		v, err := call.Input()
		if err != nil {
			return nil, err
		}
		return t.Fields(typ, v)
	}
	grant := func(call *session.ServerCall) (Grant, error) {
		g, ok := h.tokens.Resolve(TokenOf(call.Metadata()))
		if !ok {
			return Grant{}, session.Errorf(status.PermissionDenied, "the call carries no token Rookery gave")
		}
		return g, nil
	}
	job := func(call *session.ServerCall) (api.JobRun, error) {
		g, err := grant(call)
		if err != nil {
			return nil, err
		}
		if g.Job == nil {
			return nil, session.Errorf(status.PermissionDenied, "the token is no job's")
		}
		return g.Job, nil
	}
	levels := map[string]slog.Level{"debug": slog.LevelDebug, "info": slog.LevelInfo, "warn": slog.LevelWarn, "error": slog.LevelError}
	return conform.Bind(interfaces.ExtHost, HostFacet, map[string]session.Handler{
		"ExtHost.log": session.HandlerFunc(func(_ context.Context, call *session.ServerCall) (any, error) {
			m, err := in(call, "LogEntry")
			if err != nil {
				return nil, err
			}
			h.log.Log(context.Background(), levels[t.EnumName(m["level"])], sval.String(m, "message"), "plugin", sval.String(m, "plugin"))
			return nil, nil
		}),
		"ExtHost.jobProgress": session.HandlerFunc(func(ctx context.Context, call *session.ServerCall) (any, error) {
			m, err := in(call, "Progress")
			if err != nil {
				return nil, err
			}
			run, err := job(call)
			if err != nil {
				return nil, err
			}
			return nil, run.Progress(ctx, api.Progress{Done: sval.Uint(m, "done"), Total: sval.Uint(m, "total"), Note: sval.String(m, "note")})
		}),
		"ExtHost.jobLog": session.HandlerFunc(func(ctx context.Context, call *session.ServerCall) (any, error) {
			m, err := in(call, "JobLine")
			if err != nil {
				return nil, err
			}
			run, err := job(call)
			if err != nil {
				return nil, err
			}
			level := t.EnumName(m["level"])
			if level == "" {
				level = api.LogInfo
			}
			return nil, run.Log(ctx, api.LogLine{Level: level, Text: sval.String(m, "text")})
		}),
		"ExtHost.exited": session.HandlerFunc(func(_ context.Context, call *session.ServerCall) (any, error) {
			m, err := in(call, "Exited")
			if err != nil {
				return nil, err
			}
			plugin := sval.String(m, "plugin")
			h.log.Warn("a plugin's host half ended", "plugin", plugin, "message", sval.String(m, "message"))
			h.tokens.RevokePlugin(plugin)
			if h.o.OnExited != nil {
				h.o.OnExited(plugin, sval.String(m, "message"))
			}
			return nil, nil
		}),
		"ExtHost.handle": session.HandlerFunc(func(_ context.Context, call *session.ServerCall) (any, error) {
			m, err := in(call, "JobKind")
			if err != nil {
				return nil, err
			}
			g, err := grant(call)
			if err != nil {
				return nil, err
			}
			k := JobKind{Kind: sval.String(m, "kind"), MaxAttempts: int(min(sval.Uint(m, "maxAttempts"), 100)),
				Timeout: time.Duration(min(sval.Uint(m, "timeoutMs"), uint64(24*time.Hour/time.Millisecond))) * time.Millisecond}
			if err := ownKind(g.Plugin, k.Kind); err != nil {
				return nil, err
			}
			if !g.Allows("jobs") {
				return nil, session.Errorf(status.PermissionDenied, "plugin %s runs jobs, which needs the permission jobs in its plugin.json", g.Plugin)
			}
			if h.o.OnHandle == nil {
				return nil, session.Errorf(status.Unavailable, "this rookery serve runs no plugins' jobs")
			}
			if err := h.o.OnHandle(g.Plugin, k); err != nil {
				return nil, session.Errorf(codes.Of(err), "%v", err)
			}
			return nil, nil
		}),
		"ExtHost.unhandle": session.HandlerFunc(func(_ context.Context, call *session.ServerCall) (any, error) {
			v, err := call.Input()
			if err != nil {
				return nil, err
			}
			kind, _ := v.(string)
			g, err := grant(call)
			if err != nil {
				return nil, err
			}
			if err := ownKind(g.Plugin, kind); err != nil {
				return nil, err
			}
			if h.o.OnUnhandle != nil {
				h.o.OnUnhandle(g.Plugin, kind)
			}
			return nil, nil
		}),
		"ExtHost.alter": session.HandlerFunc(func(ctx context.Context, call *session.ServerCall) (any, error) {
			m, err := in(call, "AlterCollection")
			if err != nil {
				return nil, err
			}
			g, err := grant(call)
			if err != nil {
				return nil, err
			}
			if !g.Migrating {
				return nil, session.Errorf(status.PermissionDenied, "a plugin alters its collections only in its migrateData, during an upgrade")
			}
			if h.o.OnAlter == nil {
				return nil, session.Errorf(status.Unavailable, "this rookery serve keeps no collections")
			}
			a := Alter{Op: sval.String(m, "op"), Collection: sval.String(m, "collection"), From: sval.String(m, "from"),
				To: sval.String(m, "to"), Field: sval.String(m, "field")}
			if err := h.o.OnAlter(ctx, g.Plugin, a); err != nil {
				return nil, session.Errorf(codes.Of(err), "%v", err)
			}
			return nil, nil
		}),
	})
}

// ownKind checks that a job kind is under a plugin's own id.
func ownKind(plugin, kind string) error {
	if plugin == "" || !strings.HasPrefix(kind, plugin+".") || len(kind) == len(plugin)+1 {
		return session.Errorf(status.PermissionDenied, "plugin %s handles only job kinds %s.<name>, not %q", plugin, plugin, kind)
	}
	return nil
}
