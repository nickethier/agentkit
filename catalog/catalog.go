// Package catalog is an immutable registry of agent tools. It groups tools,
// produces filtered views, validates tool input against each tool's JSON
// Schema, and searches tool names and descriptions. A view is
// self-contained: nothing outside it is searchable, describable, or
// returned.
package catalog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/nickethier/agentkit/core"
)

// Group is a named set of related tools supplied at registration.
type Group struct {
	Name        string
	Description string
	Tags        []string
	Tools       []core.Tool
}

// Kind distinguishes group entries from tool entries.
type Kind string

const (
	KindGroup Kind = "group"
	KindTool  Kind = "tool"
)

// ToolInfo describes a registered tool and the group it belongs to.
type ToolInfo struct {
	Name, Group, Description string
	Tags                     []string // the group's tags
}

// GroupInfo summarizes a group as seen through a catalog view.
type GroupInfo struct {
	Name, Description string
	ToolCount         int
}

// Entry is the full description of one tool or group.
type Entry struct {
	ID          string
	Kind        Kind
	Group       string          // a group's own name for KindGroup
	Description string          // full description
	Schema      json.RawMessage // tools only
	Tools       []ToolInfo      // groups only: visible tools, registration order
}

// NotFoundError reports an ID that names no visible tool or group.
type NotFoundError struct{ ID string }

func (e *NotFoundError) Error() string {
	return "catalog: no tool or group named " + strconv.Quote(e.ID)
}

type toolEntry struct {
	info    ToolInfo
	schema  json.RawMessage  // copy of Tool.Schema() at registration
	effects core.ToolEffects // core.EffectsOf(raw) at registration
	raw     core.Tool        // the registered tool
	tool    core.Tool        // what Tools()/Lookup return: raw wrapped with input validation

	// unvalidated is set when the schema is empty or cannot be compiled,
	// so the tool runs without input validation.
	unvalidated bool
}

type groupEntry struct {
	name, description string
	tags              []string
	tools             []*toolEntry // visible tools in this catalog, registration order
}

// Catalog is an immutable set of visible groups and tools. The zero value
// is an empty catalog.
type Catalog struct {
	groups      []*groupEntry
	groupByName map[string]*groupEntry
	tools       []*toolEntry
	toolByName  map[string]*toolEntry
	revision    string
	index       *searchIndex
}

// New validates groups and builds a catalog from copies of them.
func New(groups []Group) (*Catalog, error) {
	groupNames := make(map[string]bool, len(groups))
	toolNames := make(map[string]bool)
	entries := make([]*groupEntry, 0, len(groups))
	for gi, g := range groups {
		if g.Name == "" {
			return nil, fmt.Errorf("catalog: group %d has an empty name", gi)
		}
		if strings.TrimSpace(g.Description) == "" {
			return nil, fmt.Errorf("catalog: group %q has an empty description", g.Name)
		}
		if len(g.Tools) == 0 {
			return nil, fmt.Errorf("catalog: group %q has no tools", g.Name)
		}
		ge := &groupEntry{name: g.Name, description: g.Description, tags: slices.Clone(g.Tags)}
		for ti, t := range g.Tools {
			if t == nil {
				return nil, fmt.Errorf("catalog: group %q tool %d is nil", g.Name, ti)
			}
			name := t.Name()
			if name == "" {
				return nil, fmt.Errorf("catalog: group %q tool %d has an empty name", g.Name, ti)
			}
			desc := t.Description()
			if strings.TrimSpace(desc) == "" {
				return nil, fmt.Errorf("catalog: tool %q has an empty description", name)
			}
			schema := slices.Clone(t.Schema())
			ge.tools = append(ge.tools, &toolEntry{
				info:    ToolInfo{Name: name, Group: g.Name, Description: desc, Tags: ge.tags},
				schema:  schema,
				effects: core.EffectsOf(t),
				raw:     t,
			})
		}
		entries = append(entries, ge)
	}
	// Uniqueness checks run after per-entry checks so the error order matches
	// the documented validation order.
	for _, ge := range entries {
		if groupNames[ge.name] {
			return nil, fmt.Errorf("catalog: duplicate group %q", ge.name)
		}
		groupNames[ge.name] = true
	}
	for _, ge := range entries {
		for _, te := range ge.tools {
			if toolNames[te.info.Name] {
				return nil, fmt.Errorf("catalog: duplicate tool %q", te.info.Name)
			}
			toolNames[te.info.Name] = true
		}
	}
	for _, ge := range entries {
		for _, te := range ge.tools {
			if groupNames[te.info.Name] {
				return nil, fmt.Errorf("catalog: tool %q has the same name as a group", te.info.Name)
			}
		}
	}
	for _, ge := range entries {
		for _, te := range ge.tools {
			if len(te.schema) > 0 && !json.Valid(te.schema) {
				return nil, fmt.Errorf("catalog: tool %q schema is not valid JSON", te.info.Name)
			}
			rs, err := compileSchema(te.schema)
			te.unvalidated = err != nil || rs == nil
			if err != nil {
				rs = nil
			}
			te.tool = wrap(te.raw, rs, te.effects)
		}
	}
	return assemble(entries), nil
}

// assemble builds a self-contained Catalog from visible groups. New and
// Filter both call it, so a view equals a catalog built from its contents.
func assemble(groups []*groupEntry) *Catalog {
	c := &Catalog{
		groups:      groups,
		groupByName: make(map[string]*groupEntry, len(groups)),
		toolByName:  make(map[string]*toolEntry),
	}
	for _, g := range groups {
		c.groupByName[g.name] = g
		for _, t := range g.tools {
			c.tools = append(c.tools, t)
			c.toolByName[t.info.Name] = t
		}
	}
	c.revision = revision(groups, c.tools)
	c.index = buildIndex(groups)
	return c
}

// emptyRevision is the revision of a catalog with no groups; a zero-value
// Catalog reports it.
var emptyRevision = revision(nil, nil)

// revision hashes visible tools sorted by name (group, name, description,
// schema, each NUL-terminated), then visible groups sorted by name (name,
// description, and tags, each NUL-terminated, followed by \x01).
func revision(groups []*groupEntry, tools []*toolEntry) string {
	sortedTools := slices.Clone(tools)
	slices.SortFunc(sortedTools, func(a, b *toolEntry) int { return strings.Compare(a.info.Name, b.info.Name) })
	h := sha256.New()
	for _, t := range sortedTools {
		for _, field := range [][]byte{[]byte(t.info.Group), []byte(t.info.Name), []byte(t.info.Description), t.schema} {
			h.Write(field)
			h.Write([]byte{0})
		}
	}
	sortedGroups := slices.Clone(groups)
	slices.SortFunc(sortedGroups, func(a, b *groupEntry) int { return strings.Compare(a.name, b.name) })
	for _, g := range sortedGroups {
		for _, field := range append([]string{g.name, g.description}, g.tags...) {
			h.Write([]byte(field))
			h.Write([]byte{0})
		}
		h.Write([]byte{1})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Filter returns a view holding the tools for which keep returns true.
// Groups left with no tools are dropped. A view never widens its source.
func (c *Catalog) Filter(keep func(ToolInfo) bool) *Catalog {
	var groups []*groupEntry
	for _, g := range c.groups {
		var tools []*toolEntry
		for _, t := range g.tools {
			if keep(t.info.copy()) {
				tools = append(tools, t)
			}
		}
		if len(tools) > 0 {
			groups = append(groups, &groupEntry{name: g.name, description: g.description, tags: g.tags, tools: tools})
		}
	}
	return assemble(groups)
}

// InGroups keeps tools that belong to one of the named groups.
func InGroups(names ...string) func(ToolInfo) bool {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return func(ti ToolInfo) bool { return set[ti.Group] }
}

// Groups returns visible groups in registration order.
func (c *Catalog) Groups() []GroupInfo {
	out := make([]GroupInfo, len(c.groups))
	for i, g := range c.groups {
		out[i] = GroupInfo{Name: g.name, Description: g.description, ToolCount: len(g.tools)}
	}
	return out
}

// Tools returns visible tools in group registration order, then tool order.
func (c *Catalog) Tools() []core.Tool {
	out := make([]core.Tool, len(c.tools))
	for i, t := range c.tools {
		out[i] = t.tool
	}
	return out
}

// Lookup returns the visible tool with the given name.
func (c *Catalog) Lookup(name string) (core.Tool, bool) {
	t, ok := c.toolByName[name]
	if !ok {
		return nil, false
	}
	return t.tool, true
}

// Revision is a hex SHA-256 over the visible tools (group, name,
// description, schema) and visible groups (name, description, tags). Equal
// contents yield equal revisions.
func (c *Catalog) Revision() string {
	if c.revision == "" {
		return emptyRevision
	}
	return c.revision
}

// Get returns entries for ids in requested order, dropping duplicates. Any
// ID that names no visible tool or group yields a *NotFoundError.
func (c *Catalog) Get(ids []string) ([]Entry, error) {
	seen := make(map[string]bool, len(ids))
	out := make([]Entry, 0, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if t, ok := c.toolByName[id]; ok {
			out = append(out, Entry{
				ID:          id,
				Kind:        KindTool,
				Group:       t.info.Group,
				Description: t.info.Description,
				Schema:      slices.Clone(t.schema),
			})
			continue
		}
		if g, ok := c.groupByName[id]; ok {
			tools := make([]ToolInfo, len(g.tools))
			for i, t := range g.tools {
				tools[i] = t.info.copy()
			}
			out = append(out, Entry{ID: id, Kind: KindGroup, Group: g.name, Description: g.description, Tools: tools})
			continue
		}
		return nil, &NotFoundError{ID: id}
	}
	return out, nil
}

// copy returns info with its own Tags slice so callers cannot mutate the
// catalog's group tags.
func (ti ToolInfo) copy() ToolInfo {
	ti.Tags = slices.Clone(ti.Tags)
	return ti
}
