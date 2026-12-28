# grok

A high-performance, pure-Go 1.18 Grok pattern parser and execution engine (forked from [github.com/vjeantet/grok](https://github.com/vjeantet/grok)) used in [GuanceCloud](https://www.guance.com/) Pipeline and DataKit.

## Highlights

- **Pure-Go 3-Tier Lazy DFA Engine**: Compiles standard Go `regexp/syntax` (`syntax.Perl`) programs directly into a UTF-8 byte-level Thompson NFA + Lazy DFA — **zero pattern-specific fastpaths, zero `unsafe`, zero assembly, zero external runtime dependencies**.
- **100% Go `regexp` Semantic Compatibility**: Preserves exact Leftmost-First matching, lookarounds (`^`, `$`, `\A`, `\z`, `(?m)`, `\b`, `\B`), Unicode/CJK case folding, and invalid UTF-8 (`U+FFFD`) semantics; verified by 1,000,000+ differential random tests and coverage-guided Go fuzzing against `regexp.Regexp`.
- **Zero-Allocation / Zero-Boxing Hot Path**: Streaming callback API (`RunEach` / `RunEachWithMeta`) with typed casts (`:int`, `:float`, `:bool`, `:string` / `:str`) runs at **0 B/op, 0 allocs/op**.
- **Production Safety & Observability**: Bounded compile/runtime memory budgets, self-healing cache thrash backoff, compile-time NFA complexity analyzer (`AnalyzePattern` / `Stats`), runtime execution telemetry (`RunMeta`), and an instant process-wide Kill-Switch (`SetDFAEngineEnabled` / `GUANCE_GROK_DISABLE_DFA`).

## Architecture

Every compiled `GrokRegexp` executes through a uniform 3-tier pipeline:

1. **Sound SIMD Literal Prefilter** (`dfa_nfa.go`)
   - Single-pass `O(|AST|)` bottom-up extractor computes sound `literalPrefix` and `requiredLiteral` (capped at 32 bytes), delegating to Go stdlib SIMD `strings.Index` / `strings.IndexByte`.
2. **Forward/Reverse Lazy DFA + Windowed Pooled Backtracker** (`dfa_nfa.go`, `dfa_lazy.go`, `dfa_engine.go`)
   - Byte-level UTF-8 Thompson NFA with minimal byte equivalence classes (`byteClasses [256]uint8`) and 128-bit ASCII bitmaps.
   - Leftmost-First Forward Lazy DFA (4× unrolled hot scan loop) with 1-byte delayed lookaround resolution and 3-regime origin sentinel tracking (`matchedOrigin`), mathematically proving `start == startPos` in a single pass and skipping Reverse DFA on origin matches.
   - Longest-Match Reverse Lazy DFA (built lazily via `sync.Once` only when needed) with zero-alloc `O(k log k)` introsort.
   - Windowed pooled bounded backtracker extracts exact submatch captures strictly inside `[start, end]`, with compile-time `nfaAlt` first-byte / non-ASCII pruning, unambiguous 1-byte ASCII self-loop fast-scan, chained `nfaByte`/`nfaCapture` loops, lazy `btVisited` allocation, distinct-predecessor visited compression, and 32-bit overflow-safe bounds.
3. **Hard-Limit Stdlib Fallback & Global Kill-Switch**
   - Automatically falls back to Go's stdlib `regexp.Regexp` on invalid UTF-8 (`U+FFFD`), low-reuse DFA cache thrashing (with per-cache self-healing exponential backoff `16..256`), or backtracker window/stack caps.

## Installation

```bash
go get github.com/GuanceCloud/grok@latest
```

## Quick Start

### Basic & Typed Captures

Grok supports typed capture declarations via `%{SYNTAX:name:type}` where `type` is `int`, `float`, `bool`, `string`, or `str`:

```go
package main

import (
	"fmt"

	"github.com/GuanceCloud/grok"
)

func main() {
	de, errs := grok.DenormalizePatternsFromMap(grok.CopyDefalutPatterns())
	if len(errs) != 0 {
		panic(errs)
	}

	pattern := `%{IPORHOST:client_ip} \[%{HTTPDATE:time}\] "%{WORD:method} %{NOTSPACE:path} HTTP/%{NUMBER:http_ver:float}" %{INT:status:int} %{INT:bytes:int} ssl=%{WORD:ssl:bool}`
	g, err := grok.CompilePattern(pattern, grok.PatternStorage{de})
	if err != nil {
		panic(err)
	}

	line := `10.0.0.8 [28/Dec/2026:08:00:01 +0800] "GET /api/orders?id=42 HTTP/1.1" 200 1024 ssl=true`
	vals, err := g.RunWithTypeInfo(line, true)
	if err != nil {
		panic(err)
	}

	for i, name := range g.MatchNames() {
		fmt.Printf("%-10s = %#v (%T)\n", name, vals[i], vals[i])
	}
}
```

### Zero-Allocation / Zero-Boxing Streaming (`RunEach`)

For high-throughput pipelines (`pipeline-go`, log collectors), use `RunEach` to iterate named captures without allocating output slices or boxing values into `any`:

```go
err := g.RunEach(line, true, func(idx int, name, raw string, kind grok.ValueKind) bool {
	switch kind {
	case grok.ValueKindInt:
		_ = grok.ParseInt(raw)
	case grok.ValueKindFloat:
		_ = grok.ParseFloat(raw)
	case grok.ValueKindBool:
		_ = grok.ParseBool(raw)
	default:
		_ = raw
	}
	return true
})
```

### Reusable Buffers & Multi-Pattern Routing

```go
// Reuse typed or string slice buffers across calls:
anyBuf := make([]any, 0, g.MatchCount())
typedVals, err := g.RunWithTypeInfoTo(line, true, anyBuf)

// Evaluate multiple compiled matchers in priority order:
set, err := grok.NewMatcherSet([]grok.MatcherSetPattern{
	{ID: "nginx", Matcher: nginxMatcher},
	{ID: "sshd", Matcher: sshdMatcher},
})
strBuf := make([]string, 0, set.MatchCount())
matchedID, vals, err := set.RunFirstTo(line, true, strBuf)
```

### Duplicate Named Captures in Alternations

Patterns with repeated capture names across alternation branches (such as built-in `%{HTTPD_ERRORLOG}` or `(?:%{IPV4:client_ip}|\[%{IPV6:client_ip}\])`) automatically resolve to the rightmost participating (matched) capture group rather than overwriting a matched branch with an empty string.

## Observability, Static Analysis & Kill-Switch

### Runtime Telemetry (`RunMeta`)

Pass a `*grok.RunMeta` to `RunWithMeta`, `RunToWithMeta`, `RunWithTypeInfoWithMeta`, `RunWithTypeInfoToWithMeta`, or `RunEachWithMeta` (passing `nil` incurs zero overhead):

```go
var meta grok.RunMeta
err := g.RunEachWithMeta(line, true, &meta, fn)
// meta.Path:           "lazy_dfa" | "fallback" | "regexp"
// meta.FallbackReason: "none" | "dfa_disabled" | "compile_risk" | "invalid_utf8" | "dfa_thrash" | "backtrack_cap"
// meta.PatternHash:    stable FNV-64a pattern hash
```

### Compile-Time NFA Complexity Analysis

Inspect pattern complexity, anchoring, wildcard nesting, and risk classification at compile or validation time:

```go
stats := g.Stats() // or grok.AnalyzePattern(rawRegex)
// stats.NumInst, stats.AnchoredStart, stats.WildcardCount, stats.Risk ("low"|"medium"|"high"|"critical"), stats.Warnings, stats.Suggestions
```

### Process-Wide Kill-Switch

Switch all compiled matchers immediately to Go stdlib `regexp.Regexp` without restarting or recompiling:

```go
// Runtime toggle:
grok.SetDFAEngineEnabled(false)
defer grok.SetDFAEngineEnabled(true)
```

Or disable at process startup via environment variable:

```bash
GUANCE_GROK_DISABLE_DFA=1 ./your-service
```

## Safety Limits

| Guard | Limit | Purpose |
|---|---|---|
| Pattern DAG expansion depth | `128` | Prevents cyclic / exponentially nested pattern definitions |
| Expanded pattern length | `4 MiB` (`100,000` refs) | Bounds denormalization memory and time |
| Compiled regexp CLOCK cache | `4,096` entries / `64 MiB` | Bounds key + `byteNFA` resident memory with panic-safe singleflight |
| Byte NFA instruction cap | `16,384` instructions | Caps compile-time NFA size (falls back to stdlib above limit) |
| Per-goroutine Lazy DFA cache | `512 KiB` / `2,048` states | Prevents state explosion; low-reuse overflow triggers self-healing backoff (`16..256`) |
| Windowed backtracker caps | `512 KiB` bitset / `16,384` stack frames | Prevents OOM / deep stack retention in `sync.Pool` |

## Benchmarks

Measured on Apple M5 (`go test -bench='BenchmarkCompare' .`), comparing the built-in 3-tier Lazy DFA engine vs Go stdlib `regexp.Regexp` (`SetDFAEngineEnabled(false)`):

| Workload | Go stdlib `regexp` | `grok` Lazy DFA | Speedup | Allocs (`RunEach` / `RunTo`) |
|---|---:|---:|---:|---:|
| 16 KiB Java stacktrace mismatch (`COMBINEDAPACHELOG`) | 4,462,466 ns | **175.5 ns** | **25,427×** | `0 B / 0 allocs` |
| 16 KiB Java stacktrace mismatch (`IPV6`, pure DFA) | 2,178,242 ns | **23,378 ns** | **93.2×** | `0 allocs` |
| `COMMONAPACHELOG` (`Run`) | 12,342 ns | **622.6 ns** | **19.8×** | `1 alloc` |
| `RunEachPipelineAccess` (typed, streaming) | 14,754 ns | **777.5 ns** | **19.0×** | **`0 B / 0 allocs`** |
| Linux `iptables` netfilter drop (typed `RunEach`) | 15,566 ns | **1,333 ns** | **11.7×** | **`0 B / 0 allocs`** |
| HAProxy HTTP access (typed `RunEach`) | 18,484 ns | **1,753 ns** | **10.5×** | **`0 B / 0 allocs`** |
| Traefik access (typed `RunEach`) | 6,945 ns | **1,355 ns** | **5.1×** | **`0 B / 0 allocs`** |
| Linux `sshd` IPv6 failed auth (typed `RunEach`) | 4,328 ns | **960 ns** | **4.5×** | **`0 allocs`** |
| WAF ModSecurity SQLi alert (typed `RunEach`) | 4,534 ns | **1,034 ns** | **4.4×** | **`0 B / 0 allocs`** |
| MySQL multiline slow query (typed `RunEach`) | 5,975 ns | **1,631 ns** | **3.7×** | **`0 allocs`** |
| CoreDNS IPv4/IPv6 query (typed `RunEach`) | 2,950 ns | **960 ns** | **3.1×** | **`0 B / 0 allocs`** |

Across 33 real-world typed production log patterns (Linux system, K8s/mesh/proxy, Java/Go/Python/Node/Rust apps, MySQL/PostgreSQL/ClickHouse/Redis/MongoDB/ES, CoreDNS/WAF/firewall), `RunEach` wins **33/33** patterns with a **~3× median speedup** at **0 allocs/op**, and has been differentially validated against Go stdlib `regexp` across 300+ production GuanceCloud/TrueWatch/SIEM pipelines with 0 discrepancies.

## License

Apache-2.0. See [LICENSE](LICENSE).
