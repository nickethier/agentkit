package codeexec

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"unicode/utf8"

	"github.com/nickethier/agentkit/catalog"
)

// catalogPrelude defines searchTools and describeTools on top of the
// discovery host functions. Discovery runs synchronously on the VM goroutine
// and uses no tool-call slots.
const catalogPrelude = `
const __searchToolsHost = __searchTools;
const __describeToolsHost = __describeTools;
const __discovery = (s) => {
  const r = JSON.parse(s);
  if (r.ok) return r.value;
  const e = new Error(r.message);
  e.code = r.code;
  throw e;
};
globalThis.searchTools = async (query, options) => {
  if (typeof query !== "string") throw new TypeError("query must be a string");
  return __discovery(__searchToolsHost(query, JSON.stringify(options ?? {})));
};
globalThis.describeTools = async (ids, options) => {
  if (!Array.isArray(ids) || !ids.every((x) => typeof x === "string")) throw new TypeError("ids must be an array of strings");
  return __discovery(__describeToolsHost(JSON.stringify(ids), JSON.stringify(options ?? {})));
};
`

// Discovery limits and the error codes scripts see on Error.code.
const (
	maxDescribeIDs         = 10
	maxDescribeResultBytes = 65536
	maxSignatureRunes      = 300

	codeInvalidQuery   = "INVALID_QUERY"
	codeLimitExceeded  = "LIMIT_EXCEEDED"
	codeNotFound       = "NOT_FOUND"
	codeResultTooLarge = "RESULT_TOO_LARGE"
)

// discovery serves searchTools and describeTools for one script over a
// catalog view.
type discovery struct {
	catalog     *catalog.Catalog
	unvalidated map[string]bool
	// toolByIdent maps each visible tool's script identifier to its catalog
	// name. Identifiers are unique because bindTools rejects collisions.
	toolByIdent map[string]string
}

func newDiscovery(c *catalog.Catalog) *discovery {
	d := &discovery{catalog: c, unvalidated: map[string]bool{}, toolByIdent: map[string]string{}}
	for _, name := range c.Unvalidated() {
		d.unvalidated[name] = true
	}
	for _, t := range c.Tools() {
		d.toolByIdent[jsIdent(t.Name())] = t.Name()
	}
	return d
}

// catalogName resolves an id a script passed to a catalog tool or group
// name. A catalog tool name wins, then a tool identifier; anything else is
// passed through unchanged as a group name or unknown id.
func (d *discovery) catalogName(id string) string {
	if _, ok := d.catalog.Lookup(id); ok {
		return id
	}
	if name, ok := d.toolByIdent[id]; ok {
		return name
	}
	return id
}

// scriptID is the id discovery returns for a catalog entry: the script
// identifier for tools, the group name for groups.
func scriptID(kind catalog.Kind, name string) string {
	if kind == catalog.KindTool {
		return jsIdent(name)
	}
	return name
}

// discoveryError is a rejection with a script-visible code.
type discoveryError struct{ code, message string }

// reply encodes a discovery result as the JSON envelope __discovery decodes.
func reply(value any, derr *discoveryError) string {
	var env any
	if derr != nil {
		env = struct {
			OK      bool   `json:"ok"`
			Code    string `json:"code"`
			Message string `json:"message"`
		}{false, derr.code, derr.message}
	} else {
		env = struct {
			OK    bool `json:"ok"`
			Value any  `json:"value"`
		}{true, value}
	}
	b, err := json.Marshal(env)
	if err != nil {
		return `{"ok":false,"code":"INVALID_QUERY","message":"cannot encode discovery result"}`
	}
	return string(b)
}

type toolMatch struct {
	ID          string       `json:"id"`
	Kind        catalog.Kind `json:"kind"`
	Group       string       `json:"group"`
	Description string       `json:"description"`
	Signature   string       `json:"signature,omitempty"`
	Score       float64      `json:"score"`
}

// search implements searchTools(query, options).
func (d *discovery) search(query, optionsJSON string) string {
	var opts struct {
		Limit *float64 `json:"limit"`
		Kind  *string  `json:"kind"`
	}
	if err := json.Unmarshal([]byte(optionsJSON), &opts); err != nil {
		return reply(nil, &discoveryError{codeInvalidQuery, "options must be an object with optional limit and kind"})
	}
	var so catalog.SearchOptions
	if opts.Limit != nil {
		l := *opts.Limit
		if l != math.Trunc(l) || math.IsInf(l, 0) {
			return reply(nil, &discoveryError{codeInvalidQuery, "limit must be an integer"})
		}
		if l < 0 || l > catalog.MaxSearchLimit {
			return reply(nil, &discoveryError{codeLimitExceeded, fmt.Sprintf("limit %v is outside 0..%d", l, catalog.MaxSearchLimit)})
		}
		so.Limit = int(l)
	}
	if opts.Kind != nil {
		switch *opts.Kind {
		case "any":
		case "group":
			so.Kind = catalog.KindGroup
		case "tool":
			so.Kind = catalog.KindTool
		default:
			return reply(nil, &discoveryError{codeInvalidQuery, `kind must be "group", "tool", or "any"`})
		}
	}
	matches, err := d.catalog.Search(query, so)
	switch {
	case errors.Is(err, catalog.ErrLimitExceeded):
		return reply(nil, &discoveryError{codeLimitExceeded, err.Error()})
	case errors.Is(err, catalog.ErrInvalidQuery):
		return reply(nil, &discoveryError{codeInvalidQuery, err.Error()})
	case err != nil:
		return reply(nil, &discoveryError{codeInvalidQuery, err.Error()})
	}
	out := make([]toolMatch, len(matches))
	for i, m := range matches {
		out[i] = toolMatch{ID: scriptID(m.Kind, m.ID), Kind: m.Kind, Group: m.Group, Description: m.Description, Score: m.Score}
		if m.Kind != catalog.KindTool {
			continue
		}
		entries, err := d.catalog.Get([]string{m.ID})
		if err != nil || len(entries) != 1 {
			continue
		}
		sig := renderSignature(d.tsTool(m.ID, entries[0].Description, entries[0].Schema))
		if utf8.RuneCountInString(sig) <= maxSignatureRunes {
			out[i].Signature = sig
		}
	}
	return reply(out, nil)
}

type toolDescription struct {
	ID          string       `json:"id"`
	Kind        catalog.Kind `json:"kind"`
	Group       string       `json:"group"`
	Description string       `json:"description"`
	Declaration string       `json:"declaration"`
}

// describe implements describeTools(ids, options).
func (d *discovery) describe(idsJSON, optionsJSON string) string {
	var ids []string
	if err := json.Unmarshal([]byte(idsJSON), &ids); err != nil {
		return reply(nil, &discoveryError{codeInvalidQuery, "ids must be an array of strings"})
	}
	if len(ids) > maxDescribeIDs {
		return reply(nil, &discoveryError{codeLimitExceeded, fmt.Sprintf("describeTools takes at most %d ids, got %d", maxDescribeIDs, len(ids))})
	}
	var opts struct {
		Detail *string `json:"detail"`
	}
	if err := json.Unmarshal([]byte(optionsJSON), &opts); err != nil {
		return reply(nil, &discoveryError{codeInvalidQuery, "options must be an object with optional detail"})
	}
	detail := tsFull
	if opts.Detail != nil {
		switch *opts.Detail {
		case "full":
		case "summary":
			detail = tsSummary
		default:
			return reply(nil, &discoveryError{codeInvalidQuery, `detail must be "summary" or "full"`})
		}
	}
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = d.catalogName(id)
	}
	entries, err := d.catalog.Get(names)
	if err != nil {
		var nf *catalog.NotFoundError
		if errors.As(err, &nf) {
			return reply(nil, &discoveryError{codeNotFound, "no tool or group named " + strconv.Quote(nf.ID)})
		}
		return reply(nil, &discoveryError{codeInvalidQuery, err.Error()})
	}
	out := make([]toolDescription, len(entries))
	for i, e := range entries {
		var tools []tsTool
		if e.Kind == catalog.KindTool {
			tools = []tsTool{d.tsTool(e.ID, e.Description, e.Schema)}
		} else {
			members := make([]string, len(e.Tools))
			for j, ti := range e.Tools {
				members[j] = ti.Name
			}
			memberEntries, err := d.catalog.Get(members)
			if err != nil {
				return reply(nil, &discoveryError{codeNotFound, err.Error()})
			}
			for _, me := range memberEntries {
				tools = append(tools, d.tsTool(me.ID, me.Description, me.Schema))
			}
		}
		out[i] = toolDescription{ID: scriptID(e.Kind, e.ID), Kind: e.Kind, Group: e.Group, Description: e.Description, Declaration: renderDeclaration(tools, detail)}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return reply(nil, &discoveryError{codeInvalidQuery, "cannot encode describeTools result"})
	}
	if len(b) > maxDescribeResultBytes {
		return reply(nil, &discoveryError{codeResultTooLarge, fmt.Sprintf(`describeTools result is %d bytes, over the %d-byte limit; use detail "summary" or fewer ids`, len(b), maxDescribeResultBytes)})
	}
	return reply(json.RawMessage(b), nil)
}

// tsTool builds the renderer's view of the named catalog tool.
func (d *discovery) tsTool(name, description string, schema json.RawMessage) tsTool {
	return tsTool{Ident: jsIdent(name), Description: description, Schema: schema, Validated: !d.unvalidated[name]}
}
