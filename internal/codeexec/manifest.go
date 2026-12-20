package codeexec

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickethier/agentkit/catalog"
)

// HostAPIVersion changes whenever the prelude, bindings or intrinsics change
// in a script-observable way. A journaled script replays only under the same
// version.
const HostAPIVersion = "cm-4"

// quickJSModule is the module whose version pins the JavaScript engine.
const quickJSModule = "modernc.org/quickjs"

// Manifest fixes everything an AgentMode script's behaviour depends on
// besides its deliveries: the source, the host API and engine it ran under,
// what discovery can observe, its PRNG seed and virtual clock start, its
// deadline and its limits. It is journaled before the script starts, so a
// replay can run the same script and refuse a build that would observe a
// different world.
type Manifest struct {
	// CodeExecutionID identifies the run; OperationID reports
	// "<CodeExecutionID>#<ordinal>". Required with Script.Journal.
	CodeExecutionID string `json:"codeExecutionId"`
	Source          string `json:"source"`
	// SourceSHA256 is "sha256:" + lowercase hex of Source.
	SourceSHA256   string `json:"sourceSha256"`
	HostAPIVersion string `json:"hostAPIVersion"`
	// QuickJSVersion is the engine module version in this build, "unknown"
	// when the build records none.
	QuickJSVersion string `json:"quickJSVersion"`
	// CatalogHash covers everything discovery and the bindings expose; see
	// CatalogHash.
	CatalogHash string `json:"catalogHash"`
	// Seed seeds Math.random in AgentMode.
	Seed [16]byte `json:"seed"`
	// ClockStart is the AgentMode virtual clock's first reading: Date.now()
	// returns it until the first delivery.
	ClockStart time.Time `json:"clockStart"`
	// Deadline ends the script when reached; zero means none. In AgentMode
	// it also bounds the wait for effectful calls still running when the
	// script ends.
	Deadline time.Time `json:"deadline"`
	// Limits are the run's effective limits; see NewManifest.
	Limits RuntimeLimits `json:"limits"`
	// StateRevision is the KV revision the script reads from, its head when
	// the script started; store() writes commit on top of it. 0 without a KV.
	StateRevision uint64 `json:"stateRevision,omitempty"`
}

// ManifestState describes the state stores a script runs with: whether it
// has a KV and blobs, and the KV revision it starts from (KV.Head when the
// script starts; 0 without a KV).
type ManifestState struct {
	KV, Blobs bool
	Revision  uint64
}

// NewManifest builds the manifest of a script run, deriving the source hash,
// host API version, engine version and catalog hash from the current build.
// It records the effective limits, defaults applied, so a replay runs under
// the limits the run had even if the defaults change; limits Execute would
// reject are recorded as given.
func NewManifest(codeExecutionID, source string, bindings []Binding, cat *catalog.Catalog, st ManifestState, seed [16]byte, clockStart, deadline time.Time, l RuntimeLimits) Manifest {
	if effective, err := normalizeRuntimeLimits(l); err == nil {
		l = effective
	}
	return Manifest{
		CodeExecutionID: codeExecutionID,
		Source:          source,
		SourceSHA256:    sha256Hex([]byte(source)),
		HostAPIVersion:  HostAPIVersion,
		QuickJSVersion:  quickJSVersion(),
		CatalogHash:     catalogHash(bindings, cat, st.KV, st.Blobs),
		Seed:            seed,
		ClockStart:      clockStart,
		Deadline:        deadline,
		Limits:          l,
		StateRevision:   st.Revision,
	}
}

// CatalogHash identifies what a script can observe of its tools and how
// recovery treats them: the catalog view's revision ("" without a catalog),
// the bindings' paths, kinds, targets and declared effects in Script order, and each group's members in the order
// describeTools renders them. The catalog revision sorts tools, so member
// order is hashed separately; two views with the same revision can still
// render different declarations. The parts are hashed as one JSON document,
// so no field value can be mistaken for a separator.
func CatalogHash(bindings []Binding, cat *catalog.Catalog) string {
	return catalogHash(bindings, cat, false, false)
}

// catalogHash is CatalogHash of a script that also has the state stores kv
// and blobs select. They add a "state" field only when either is set, so a
// script without state hashes as CatalogHash does.
func catalogHash(bindings []Binding, cat *catalog.Catalog, kv, blobs bool) string {
	type groupMembers struct {
		Name    string   `json:"name"`
		Members []string `json:"members"`
	}
	type binding struct {
		Path    string  `json:"path"`
		Kind    string  `json:"kind"`
		Target  string  `json:"target"`
		Effects Effects `json:"effects"`
	}
	type stores struct {
		KV    bool `json:"kv"`
		Blobs bool `json:"blobs"`
	}
	doc := struct {
		Revision string         `json:"revision"`
		Bindings []binding      `json:"bindings"`
		Groups   []groupMembers `json:"groups"`
		State    *stores        `json:"state,omitempty"`
	}{Bindings: []binding{}, Groups: []groupMembers{}}
	if kv || blobs {
		doc.State = &stores{KV: kv, Blobs: blobs}
	}
	for _, b := range bindings {
		doc.Bindings = append(doc.Bindings, binding{b.Path, b.Kind, b.Target, b.Effects})
	}
	if cat != nil {
		doc.Revision = cat.Revision()
		for _, g := range cat.Groups() {
			members := []string{}
			if entries, err := cat.Get([]string{g.Name}); err == nil && len(entries) == 1 {
				for _, ti := range entries[0].Tools {
					members = append(members, ti.Name)
				}
			}
			doc.Groups = append(doc.Groups, groupMembers{Name: g.Name, Members: members})
		}
	}
	// Strings, booleans and slices of them always encode.
	b, _ := json.Marshal(doc)
	return sha256Hex(b)
}

// sha256Hex is "sha256:" + lowercase hex of b's SHA-256.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// quickJSVersion is the version of the engine module this build links, or
// "unknown".
var quickJSVersion = sync.OnceValue(func() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			if d.Path != quickJSModule {
				continue
			}
			if d.Replace != nil {
				d = d.Replace
			}
			if d.Version != "" {
				return d.Version
			}
		}
		// Go 1.25/1.26 test binaries omit Deps in ReadBuildInfo (golang/go#76926).
		// Fall back to reading go.mod during tests so manifest goldens match
		// production builds.
		if len(bi.Deps) == 0 && testing.Testing() {
			if v := quickJSVersionFromGoMod(); v != "" {
				return v
			}
		}
	}
	return "unknown"
})

func quickJSVersionFromGoMod() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		f, err := os.Open(filepath.Join(dir, "go.mod"))
		if err == nil {
			defer func() { _ = f.Close() }()
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				fields := strings.Fields(sc.Text())
				for i := 0; i+1 < len(fields); i++ {
					if fields[i] == quickJSModule && strings.HasPrefix(fields[i+1], "v") {
						return fields[i+1]
					}
				}
			}
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
