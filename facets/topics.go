package facets

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
)

type topicsFacet struct{ base }

func buildTopics(d Deps) (*node.Facet, error) {
	f := &topicsFacet{newBase(d, interfaces.Topics, "rookery.topics")}
	return f.bind(interfaces.Topics, "rookery.topics", map[string]handler{
		"Topics.publish":     f.publish,
		"Topics.consume":     f.consume,
		"Topics.inspect":     f.inspect,
		"Topics.deadLetters": f.deadLetters,
		"Topics.retry":       f.retry,
		"Topics.discard":     f.discard,
	})
}

func (f *topicsFacet) publish(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "PublishRequest")
	if err != nil {
		return nil, err
	}
	topic := sval.String(in, "topic")
	if err := c.own("topic", topic); err != nil {
		return nil, err
	}
	var payloads []api.Value
	for _, m := range sval.List(in, "messages") {
		v, err := f.valueIn(m)
		if err != nil {
			return nil, err
		}
		payloads = append(payloads, v)
	}
	first, last, err := f.d.Platform.Topics().Publish(ctx, topic, c.Principal, payloads)
	if err != nil {
		return nil, err
	}
	return f.mustStruct("Published", map[string]any{"first": first, "last": last}), nil
}

// consumeInput is one item a consumer sent, or the end of its half.
type consumeInput struct {
	variant string
	v       any
	err     error
}

// consume delivers one message at a time: the next comes once the one
// before is acked or nacked. A prefetch above 1 is taken as 1.
func (f *topicsFacet) consume(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	first, err := call.Recv(ctx)
	if err != nil {
		return nil, err
	}
	name, v := f.t.Variant("ConsumeInput", first)
	if name != "start" {
		return nil, invalid("a consumer sends start first")
	}
	start, err := f.t.Fields("Subscribe", v)
	if err != nil {
		return nil, err
	}
	topic, sub := sval.String(start, "topic"), sval.String(start, "subscription")
	if err := c.own("topic", topic); err != nil {
		return nil, err
	}
	if sub == "" {
		return nil, invalid("a subscription has a name")
	}
	t := f.d.Platform.Topics()
	if err := t.Subscribe(ctx, topic, sub, start["fromStart"] == true); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	inputs := make(chan consumeInput, 16)
	go func() {
		defer close(inputs)
		for {
			x, err := call.Recv(ctx)
			if err != nil {
				select {
				case inputs <- consumeInput{err: err}:
				case <-ctx.Done():
				}
				return
			}
			n, v := f.t.Variant("ConsumeInput", x)
			select {
			case inputs <- consumeInput{variant: n, v: v}:
			case <-ctx.Done():
				return
			}
		}
	}()
	changed := t.Changed(ctx, topic)
	var outstanding uint64 // the seq delivered and not answered, or 0
	var retry <-chan time.Time
	for {
		if outstanding == 0 {
			msg, retryAt, err := t.Next(ctx, topic, sub)
			if err != nil {
				return nil, err
			}
			retry = nil
			switch {
			case msg != nil:
				out := f.mustStruct("TopicMessage", map[string]any{"seq": msg.Seq, "publishedAt": msg.PublishedAt,
					"publishedBy": msg.PublishedBy, "attempt": uint64(msg.Attempt), "payload": f.valueOut(msg.Payload)})
				if err := call.Send(ctx, out); err != nil {
					return nil, err
				}
				outstanding = msg.Seq
			case !retryAt.IsZero():
				retry = time.After(time.Until(retryAt) + 5*time.Millisecond)
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		case <-retry:
		case in, ok := <-inputs:
			if !ok || errors.Is(in.err, io.EOF) {
				// The consumer is done; what it did not answer comes
				// again on the next consume.
				return nil, nil
			}
			if in.err != nil {
				return nil, in.err
			}
			if err := f.answer(ctx, topic, sub, in, &outstanding); err != nil {
				return nil, err
			}
		}
	}
}

func (f *topicsFacet) answer(ctx context.Context, topic, sub string, in consumeInput, outstanding *uint64) error {
	t := f.d.Platform.Topics()
	switch in.variant {
	case "ack":
		seq, _ := in.v.(uint64)
		if err := t.Ack(ctx, topic, sub, seq); err != nil {
			return err
		}
	case "nack":
		m, err := f.t.Fields("Nack", in.v)
		if err != nil {
			return err
		}
		why, err := f.failureIn(m["failure"])
		if err != nil {
			return err
		}
		if _, err := t.Nack(ctx, topic, sub, sval.Uint(m, "seq"), why, millis(sval.Uint(m, "retryAfterMs"))); err != nil {
			return err
		}
	case "start":
		return invalid("a consumer sends start once")
	default:
		return invalid("an input this side does not know")
	}
	*outstanding = 0
	return nil
}

func (f *topicsFacet) inspect(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	topic, _ := in.(string)
	if err := c.own("topic", topic); err != nil {
		return nil, err
	}
	info, err := f.d.Platform.Topics().Inspect(ctx, topic)
	if errors.Is(err, api.ErrNotFound) {
		return nil, f.t.NotFound("topic", topic)
	}
	if err != nil {
		return nil, err
	}
	subs := make([]any, len(info.Subscriptions))
	for i, s := range info.Subscriptions {
		subs[i] = f.mustStruct("SubscriptionInfo", map[string]any{"name": s.Name, "acked": s.Acked, "lag": s.Lag, "deadLetters": s.DeadLetters})
	}
	return f.mustStruct("TopicInfo", map[string]any{"topic": info.Topic, "head": info.Head, "subscriptions": subs}), nil
}

func (f *topicsFacet) deadLetters(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "DeadLetterQuery")
	if err != nil {
		return nil, err
	}
	q := api.DeadLetterQuery{Topic: sval.String(in, "topic"), Subscription: sval.String(in, "subscription"),
		After: sval.Uint(in, "after"), Limit: int(min(sval.Uint(in, "limit"), 1000))}
	if err := c.own("topic", q.Topic); err != nil {
		return nil, err
	}
	dls, err := f.d.Platform.Topics().DeadLetters(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(dls))
	for i, d := range dls {
		fl := d.Failure
		out[i] = f.mustStruct("DeadLetter", map[string]any{"subscription": d.Subscription, "seq": d.Seq,
			"payload": f.valueOut(d.Payload), "failure": f.failureOut(&fl), "attempts": uint64(d.Attempts), "at": d.At})
	}
	return out, nil
}

func (f *topicsFacet) ref(call *session.ServerCall, c caller) (topic, sub string, seq uint64, err error) {
	in, err := f.input(call, "DeadLetterRef")
	if err != nil {
		return "", "", 0, err
	}
	topic, sub, seq = sval.String(in, "topic"), sval.String(in, "subscription"), sval.Uint(in, "seq")
	return topic, sub, seq, c.own("topic", topic)
}

func (f *topicsFacet) retry(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	topic, sub, seq, err := f.ref(call, c)
	if err != nil {
		return nil, err
	}
	return nil, f.d.Platform.Topics().Retry(ctx, topic, sub, seq)
}

func (f *topicsFacet) discard(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	topic, sub, seq, err := f.ref(call, c)
	if err != nil {
		return nil, err
	}
	return nil, f.d.Platform.Topics().Discard(ctx, topic, sub, seq)
}

// ---- events

type eventsFacet struct{ base }

func buildEvents(d Deps) (*node.Facet, error) {
	f := &eventsFacet{newBase(d, interfaces.Events, "rookery.events")}
	return f.bind(interfaces.Events, "rookery.events", map[string]handler{
		"Events.publish":   f.publish,
		"Events.subscribe": f.subscribe,
	})
}

// SpaceURI is a space's resource.
func SpaceURI(id [16]byte) string { return "space://" + hex.EncodeToString(id[:]) }

func (f *eventsFacet) publish(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "EventPublish")
	if err != nil {
		return nil, err
	}
	e := api.Event{Name: sval.String(in, "name"), Source: c.Principal, At: time.Now().UTC()}
	if err := c.own("event", e.Name); err != nil {
		return nil, err
	}
	if e.Payload, err = f.valueIn(in["payload"]); err != nil {
		return nil, err
	}
	switch name, v := f.t.Variant("Audience", in["audience"]); name {
	case "everyone":
	case "principals":
		l, _ := v.([]any)
		e.Audience.Principals = strings_(l)
		if len(e.Audience.Principals) == 0 {
			return nil, invalid("an audience of principals names at least one")
		}
	case "space":
		id, ok := uuidIn(v)
		if !ok {
			return nil, invalid("a space id is a UUID")
		}
		e.Audience.Space = SpaceURI(id)
	default:
		return nil, invalid("an event has an audience")
	}
	delivered, dropped := f.d.Platform.Events().Publish(ctx, e)
	return f.mustStruct("Delivered", map[string]any{"delivered": uint64(delivered), "dropped": uint64(dropped)}), nil
}

func (f *eventsFacet) subscribe(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "EventSubscribe")
	if err != nil {
		return nil, err
	}
	names := strings_(sval.List(in, "names"))
	if len(names) == 0 {
		return nil, invalid("subscribe to at least one name")
	}
	for _, n := range names {
		if n == "" {
			return nil, invalid("an empty name")
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for e := range f.d.Platform.Events().Subscribe(ctx, c.Actor, names) {
		out := f.mustStruct("Event", map[string]any{"name": e.Name, "at": e.At, "source": e.Source, "payload": f.valueOut(e.Payload)})
		if err := call.Send(ctx, out); err != nil {
			return nil, err
		}
	}
	return nil, ctx.Err()
}
