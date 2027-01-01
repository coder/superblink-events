package faucet

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
)

const sourceListToolName = "list_sources"

// sourcesEndpoint serves every webhook source that the caller may read. Each
// call names one source, and sourceEndpoint answers it, so the event names,
// the cursors and the subscriptions are those of the source's own endpoint.
type sourcesEndpoint struct{ svc *Service }

type sourceListInput struct{}

type sourceListOutput struct {
	Sources []listedSource `json:"sources"`
}

type listedSource struct {
	Name string `json:"name"`
}

type sourcesWaitInput struct {
	Source   string  `json:"source" jsonschema:"the name of the webhook source, one that list_sources returns"`
	Cursor   *string `json:"cursor,omitempty" jsonschema:"return events after this cursor, the string that an earlier result or events/poll returned for this source"`
	TimeoutS *int    `json:"timeout_s,omitempty" jsonschema:"seconds to wait for an event, from 1 to 50, default 45"`
}

// RegisterSources adds the list_sources and wait_for_events tools and the
// methods of the MCP Events extension to srv, for every webhook source that
// Deps.SourceAccess lets the caller read, which it decides at every call.
// Build srv with ServerCapabilities, and give it neither Register nor
// RegisterSource.
func (s *Service) RegisterSources(srv *mcp.Server) {
	e := sourcesEndpoint{svc: s}
	several := "To wait for several sources, make one call for each at the same time. "
	if s.waits.limit > 0 {
		several += fmt.Sprintf("One account can hold %d waits open at once, over all its agents; events/subscribe takes more sources than that. ", s.waits.limit)
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        sourceListToolName,
		Description: "List the webhook sources that you may read now. " + sourceToolName + " takes one of their names. An operator decides who reads which source.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, Title: "List webhook sources"},
	}, e.listSources)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        sourceToolName,
		Description: "Wait for events of one webhook source and return them as soon as they arrive. " + several + "A cursor counts for its source alone. " + sourceWaitDescription,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, Title: "Wait for events of a webhook source"},
	}, e.waitForEvents)
	registerEvents(srv, e)
}

func (e sourcesEndpoint) listSources(ctx context.Context, _ *mcp.CallToolRequest, _ sourceListInput) (*mcp.CallToolResult, sourceListOutput, error) {
	names, err := e.readable(ctx)
	if err != nil {
		return nil, sourceListOutput{}, err
	}
	out := sourceListOutput{Sources: make([]listedSource, len(names))}
	for i, name := range names {
		out.Sources[i] = listedSource{Name: name}
	}
	return nil, out, nil
}

func (e sourcesEndpoint) waitForEvents(ctx context.Context, req *mcp.CallToolRequest, in sourcesWaitInput) (*mcp.CallToolResult, sourceWaitOutput, error) {
	if err := ValidateSourceName(in.Source); err != nil {
		return nil, sourceWaitOutput{}, xerrors.Errorf("source: %w", err)
	}
	return e.source(in.Source).waitForEvents(ctx, req, sourceWaitInput{Cursor: in.Cursor, TimeoutS: in.TimeoutS})
}

func (e sourcesEndpoint) listEvents(ctx context.Context, _ *mcp.ServerSession, p *eventsListParams) (*eventsListResult, error) {
	if p != nil && p.Cursor != "" {
		return nil, invalidParams("cursor is not valid, the event types fit one page")
	}
	names, err := e.readable(ctx)
	if err != nil {
		return nil, accessError(err)
	}
	events := make([]eventDescriptor, len(names))
	for i, name := range names {
		events[i] = e.source(name).describe()
	}
	return &eventsListResult{ResultType: resultComplete, Events: events}, nil
}

func (e sourcesEndpoint) pollEventsMethod(ctx context.Context, session *mcp.ServerSession, p *eventsPollParams) (*eventsPollResult, error) {
	if p == nil || p.Name == "" {
		return nil, invalidParams("name is required")
	}
	src, err := e.event(p.Name)
	if err != nil {
		return nil, err
	}
	return src.pollEventsMethod(ctx, session, p)
}

func (e sourcesEndpoint) subscribeMethod(ctx context.Context, session *mcp.ServerSession, p *subscriptionParams) (*eventsSubscribeResult, error) {
	src, err := e.subscriptionEvent(p)
	if err != nil {
		return nil, err
	}
	return src.subscribeMethod(ctx, session, p)
}

func (e sourcesEndpoint) unsubscribeMethod(ctx context.Context, session *mcp.ServerSession, p *subscriptionParams) (*eventsUnsubscribeResult, error) {
	src, err := e.subscriptionEvent(p)
	if err != nil {
		return nil, err
	}
	return src.unsubscribeMethod(ctx, session, p)
}

// readable returns the names of the sources that the caller may read now. It
// needs no scope, as events/list needs none for GitHub's events.
func (e sourcesEndpoint) readable(ctx context.Context) ([]string, error) {
	const op = "list sources"
	logger := e.svc.logger
	p, err := e.svc.caller(ctx, logger, op)
	if err != nil {
		return nil, err
	}
	if e.svc.sources == nil {
		return nil, nil
	}
	names, err := e.svc.sources.SourceNames(ctx, p)
	if err != nil {
		return nil, denied(ctx, logger.With(slog.F("login", p.Login)), op, err)
	}
	return names, nil
}

func (e sourcesEndpoint) source(name string) sourceEndpoint {
	return sourceEndpoint{svc: e.svc, name: name}
}

// subscriptionEvent returns the endpoint of the source that an
// events/subscribe or events/unsubscribe call names.
func (e sourcesEndpoint) subscriptionEvent(p *subscriptionParams) (sourceEndpoint, error) {
	if p == nil || p.malformed {
		return sourceEndpoint{}, invalidParams("params must be an object")
	}
	name, err := parseEventName(p.fields.Name)
	if err != nil {
		return sourceEndpoint{}, err
	}
	return e.event(name)
}

// event returns the endpoint of the source whose event name is name. Whether
// there is one is for the access check to say.
func (e sourcesEndpoint) event(name string) (sourceEndpoint, error) {
	if ValidateSourceName(name) != nil {
		return sourceEndpoint{}, rpcError(codeNotFound, fmt.Sprintf("unknown event type %q, the types of this endpoint are the names of the webhook sources that events/list returns", name), map[string]string{"kind": "event"})
	}
	return e.source(name), nil
}
