# Decisions in Go

`Decider` is a model-bound, non-streaming classification interface:

```go
type Decider interface {
    Decide(context.Context, DecisionInput) (DecisionResult, error)
}
```

It is separate from `Completer` and `core.Usage`. Consumers configure a backend
and model, not individual calls. This package has no provider or VM dependency.
The JSON contract is the pinned 2026-10-03 OpenRouter Decisions schema in
`testdata/openrouter-decisions-conformance.json`; the local input is a model-free
projection, not a complete OpenRouter wire request or an HTTP endpoint.

## Constructing typed inputs

```go
input, err := core.NewDecisionInput(
    json.RawMessage(`{"incident":"synthetic timeout","large":9007199254740993}`),
    map[string]core.DecisionQuestion{
        "cause": &core.ChoiceQuestion{
            Instructions: json.RawMessage(`{"ask":"Category?"}`),
            Criteria: map[string]json.RawMessage{
                "timeout": json.RawMessage(`"Timed out"`),
                "other": json.RawMessage(`null`),
            },
        },
        "severity": &core.ScoreQuestion{
            Instructions: json.RawMessage(`["Severity?"]`),
            Criteria: []json.RawMessage{
                json.RawMessage(`"None"`), json.RawMessage(`{"impact":"local"}`),
            },
        },
        "review": &core.NoulQuestion{
            Instructions: json.RawMessage(`"Human review?"`),
        },
    },
)
if err != nil { /* discard input and handle error */ }
```

Question and answer unions use concrete pointers. Check every constructor error;
constructors may return a nonnil/invalid value alongside an error, not a guaranteed
zero value. Do not mutate input maps or raw slices concurrently with `Decide`.

State and instructions must be present, non-null strings, objects or arrays.
Choice criteria are label maps of string/object/array/null descriptions. Score
criteria are ordered arrays of string/object/array descriptions, including a
one-level rubric. Optional Noul criteria, when present, require both `true` and
`false` descriptions (string/object/array, not null). Noul means probability of yes,
not a boolean. Scores are weighted rubric indices and can be fractional (1.25).

Raw JSON preserves nested structure and native Go numeric tokens such as
9007199254740993. Decoding flexible fields through `map[string]any` instead would
round integers via float64. In JavaScript, Number precision still applies: that
numeric token rounds to 9007199254740992; use the string `"9007199254740993"` for
an exact value. IDs including `__proto__` and `constructor` are ordinary map keys.

## Outputs, presence and validation

A successful Decisions envelope requires `model`, `answers` and `usage`. ID and
provider are optional pointers. Usage requires nonnegative integer input/output
counters; optional finite cost is preserved, including zero, without rate-based
estimation. These counters are not the chat/session `core.Usage` contract.

Choice requires type/choice; Score requires type/score; Noul requires type/noul.
A missing Noul is invalid while `noul: 0` is valid. Choice/Score probabilities and
confidence are optional; Score legend is optional. Maps/pointers preserve
omissions, empty maps and zero values. There is no inferred one-hot distribution
or confidence, no boolean alias or alternate mode envelope. Confidence is not
necessarily calibrated probability or permission to act.

The codec rejects unknown envelope/question/answer fields, including script
routing fields, while arbitrary keys inside flexible descriptions/state remain
valid. `ValidateDecisionInput` and request-correlated `ValidateDecisionResult`
check exact IDs/types/labels, finite [0,1] probabilities/confidence, exact
probability keys and sums within 1e-6, maximum-probability choice (ties allowed),
strict score range and weighted expectation, and supplied legend equality.
Distributions are never normalized and scores are never clamped. Distribution
helpers require **unique expected labels**: derive them from choice map keys or
consecutive rubric indices, never an arbitrary duplicate-bearing caller list.

On error only returned `Usage` is meaningful, and it may be absent; discard any
other result fields. Account reported usage before handling the error. Usage,
even a present accumulated cost, can be a lower bound when attempts have no
reported counters. Library validation and codemode caps are host policy in
addition to the protocol schema, not OpenRouter service limits. Application
thresholds, abstention, approval and authorization remain consumer policy.
