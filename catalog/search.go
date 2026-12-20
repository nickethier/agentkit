package catalog

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

var (
	ErrInvalidQuery  = errors.New("catalog: invalid query")
	ErrLimitExceeded = errors.New("catalog: limit exceeded")
)

const (
	DefaultSearchLimit = 5
	matchDescRunes     = 300 // Match.Description cap, before the "…" suffix
	MaxSearchLimit     = 20
	MaxQueryBytes      = 1024
)

// SearchOptions controls a Search call.
type SearchOptions struct {
	Limit int  // 0 means DefaultSearchLimit
	Kind  Kind // "" means both
}

// Match is one ranked search result.
type Match struct {
	ID          string
	Kind        Kind
	Group       string  // a group's own name for KindGroup
	Description string  // first line, trimmed, capped at 300 runes plus "…"
	Score       float64 // ranking hint only
}

type field int

const (
	fieldName field = iota
	fieldTags
	fieldGroup
	fieldDescription
	numFields
)

var (
	toolWeights  = [numFields]float64{3, 2, 1, 1}
	groupWeights = [numFields]float64{3, 2, 0, 1}
)

type searchDoc struct {
	id, group, description string // description = Match.Description
	kind                   Kind
	tf                     [numFields]map[string]int
	length                 [numFields]int
}

// searchIndex holds BM25F statistics over exactly one catalog's visible
// groups and tools, so hidden entries never affect scores.
type searchIndex struct {
	docs   []searchDoc
	df     map[string]int
	avglen [numFields]float64
}

const (
	bm25K1 = 1.2
	bm25B  = 0.75
)

// buildIndex indexes each group followed by its tools, in order.
func buildIndex(groups []*groupEntry) *searchIndex {
	idx := &searchIndex{df: make(map[string]int)}
	for _, g := range groups {
		var tags []string
		for _, tag := range g.tags {
			tags = append(tags, tokenize(tag)...)
		}
		groupTerms := tokenize(g.name)
		idx.add(KindGroup, g.name, g.name, g.description,
			[numFields][]string{groupTerms, tags, nil, tokenize(g.description)})
		for _, t := range g.tools {
			idx.add(KindTool, t.info.Name, g.name, t.info.Description,
				[numFields][]string{tokenize(t.info.Name), tags, groupTerms, tokenize(t.info.Description)})
		}
	}
	if n := float64(len(idx.docs)); n > 0 {
		for f := range idx.avglen {
			idx.avglen[f] /= n
		}
	}
	return idx
}

// add appends a document and accumulates df and total field lengths
// (divided into averages by buildIndex).
func (idx *searchIndex) add(kind Kind, id, group, description string, fields [numFields][]string) {
	d := searchDoc{id: id, group: group, description: capRunes(firstLine(description), matchDescRunes), kind: kind}
	seen := make(map[string]bool)
	for f, terms := range fields {
		d.tf[f] = make(map[string]int, len(terms))
		d.length[f] = len(terms)
		idx.avglen[f] += float64(len(terms))
		for _, term := range terms {
			d.tf[f][term]++
			if !seen[term] {
				seen[term] = true
				idx.df[term]++
			}
		}
	}
	idx.docs = append(idx.docs, d)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// capRunes truncates s to limit runes, marking the cut with "…".
func capRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit]) + "…"
}

// score computes the BM25F score of d for the given query terms.
func (idx *searchIndex) score(d *searchDoc, terms []string) float64 {
	weights := &toolWeights
	if d.kind == KindGroup {
		weights = &groupWeights
	}
	n := float64(len(idx.docs))
	var total float64
	for _, term := range terms {
		var tf float64
		for f := range numFields {
			c := d.tf[f][term]
			if c == 0 {
				continue
			}
			norm := 1.0
			if idx.avglen[f] != 0 {
				norm = 1 - bm25B + bm25B*float64(d.length[f])/idx.avglen[f]
			}
			tf += weights[f] * float64(c) / norm
		}
		if tf == 0 {
			continue
		}
		df := float64(idx.df[term])
		idf := math.Log(1 + (n-df+0.5)/(df+0.5))
		total += idf * tf / (bm25K1 + tf)
	}
	return total
}

// Search ranks visible groups and tools against query with BM25F over
// name, group tags, group name and description.
func (c *Catalog) Search(query string, opts SearchOptions) ([]Match, error) {
	if len(query) > MaxQueryBytes {
		return nil, fmt.Errorf("%w: query is %d bytes, max %d", ErrLimitExceeded, len(query), MaxQueryBytes)
	}
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("%w: query is empty", ErrInvalidQuery)
	}
	if opts.Limit < 0 || opts.Limit > MaxSearchLimit {
		return nil, fmt.Errorf("%w: limit %d outside 0..%d", ErrLimitExceeded, opts.Limit, MaxSearchLimit)
	}
	switch opts.Kind {
	case "", KindGroup, KindTool:
	default:
		return nil, fmt.Errorf("%w: unknown kind %q", ErrInvalidQuery, opts.Kind)
	}
	limit := opts.Limit
	if limit == 0 {
		limit = DefaultSearchLimit
	}

	var terms []string
	for _, t := range tokenize(query) {
		if !slices.Contains(terms, t) {
			terms = append(terms, t)
		}
	}
	matches := []Match{}
	if len(terms) == 0 || c.index == nil {
		return matches, nil
	}
	for i := range c.index.docs {
		d := &c.index.docs[i]
		if opts.Kind != "" && d.kind != opts.Kind {
			continue
		}
		s := c.index.score(d, terms)
		if s <= 0 {
			continue
		}
		matches = append(matches, Match{ID: d.id, Kind: d.kind, Group: d.group, Description: d.description, Score: s})
	}
	slices.SortFunc(matches, func(a, b Match) int {
		if r := cmp.Compare(b.Score, a.Score); r != 0 {
			return r
		}
		return strings.Compare(a.ID, b.ID)
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, nil
}
