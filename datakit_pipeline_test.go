package grok

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

type datakitCompiledPattern struct {
	pattern string
	matcher *GrokRegexp
}

type datakitCompiledPipeline struct {
	patterns []datakitCompiledPattern
	set      *MatcherSet
}

type datakitMatchedFixture struct {
	name      string
	collector string
	pattern   string
	line      string
	matcher   *GrokRegexp
}

func TestDatakitFixturesMatchRegexp(t *testing.T) {
	fixtures, unmatched := loadMatchedDatakitFixtures(t)
	if len(fixtures) == 0 {
		t.Fatal("expected matched datakit grok fixtures")
	}
	for _, fixture := range fixtures {
		fixture := fixture
		t.Run(fixture.name, func(t *testing.T) {
			assertRunParity(t, fixture.matcher, fixture.line, true)
		})
	}
	if len(unmatched) > 0 {
		t.Logf("unmatched fixture examples: %d", len(unmatched))
		for _, item := range unmatched {
			t.Log(item)
		}
	}
}

func TestDatakitFixturesWithTypeInfoMatchRegexp(t *testing.T) {
	fixtures, _ := loadMatchedDatakitFixtures(t)
	if len(fixtures) == 0 {
		t.Fatal("expected matched Datakit grok fixtures")
	}

	for _, fixture := range fixtures {
		fixture := fixture
		t.Run(fixture.name, func(t *testing.T) {
			assertTypedRunParity(t, fixture.matcher, fixture.line, true)
		})
	}
}

func BenchmarkDatakitFixtures(b *testing.B) {
	fixtures, _ := loadMatchedDatakitFixtures(b)
	if len(fixtures) == 0 {
		b.Fatal("expected matched datakit grok fixtures")
	}

	for _, fixture := range fixtures {
		fixture := fixture
		b.Run(fixture.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ret, err := fixture.matcher.Run(fixture.line, true)
				if err != nil {
					b.Fatal(err)
				}
				if len(ret) == 0 {
					b.Fatal("empty result")
				}
			}
		})
	}
}

func BenchmarkDatakitFixturesWithTypeInfo(b *testing.B) {
	fixtures, _ := loadMatchedDatakitFixtures(b)
	if len(fixtures) == 0 {
		b.Fatal("expected matched datakit grok fixtures")
	}

	for _, fixture := range fixtures {
		fixture := fixture
		b.Run(fixture.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ret, err := fixture.matcher.RunWithTypeInfo(fixture.line, true)
				if err != nil {
					b.Fatal(err)
				}
				if len(ret) == 0 {
					b.Fatal("empty result")
				}
			}
		})
	}
}

func mustDatakitFixtureByName(t testing.TB, name string) datakitMatchedFixture {
	t.Helper()

	fixtures, _ := loadMatchedDatakitFixtures(t)
	for _, fixture := range fixtures {
		if fixture.name == name {
			return fixture
		}
	}
	t.Fatalf("datakit fixture %q not found", name)
	return datakitMatchedFixture{}
}

func loadMatchedDatakitFixtures(t testing.TB) ([]datakitMatchedFixture, []string) {
	t.Helper()

	cases := loadDatakitFixtureCases(t)
	fixtures := make([]datakitMatchedFixture, 0, len(cases))
	unmatched := make([]string, 0)

	for _, c := range cases {
		for pipelineName, script := range c.Pipelines {
			compiled, err := compileDatakitPipeline(script)
			if err != nil {
				t.Fatalf("%s/%s compile pipeline: %v", c.Collector, pipelineName, err)
			}
			if len(compiled.patterns) == 0 {
				continue
			}

			for exampleGroup, examples := range c.Examples {
				for exampleName, line := range examples {
					name := sanitizeFixtureName(c.Collector + "/" + pipelineName + "/" + exampleGroup + "/" + exampleName)
					match, ok, err := matchDatakitExample(name, c.Collector, line, compiled)
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					if !ok {
						unmatched = append(unmatched, name)
						continue
					}
					fixtures = append(fixtures, match)
				}
			}
		}
	}

	return fixtures, unmatched
}

func compileDatakitPipeline(script string) (*datakitCompiledPipeline, error) {
	patterns := CopyDefalutPatterns()
	lines := strings.Split(script, "\n")
	out := make([]datakitCompiledPattern, 0, 4)

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		switch {
		case strings.HasPrefix(line, "add_pattern("):
			args, err := extractPipelineQuotedArgs(line)
			if err != nil {
				return nil, err
			}
			if len(args) >= 2 {
				patterns[args[0]] = args[1]
			}
		case strings.HasPrefix(line, "grok("):
			args, err := extractPipelineQuotedArgs(line)
			if err != nil {
				return nil, err
			}
			if len(args) == 0 {
				continue
			}
			matcher, err := compileDatakitPattern(args[0], patterns)
			if err != nil {
				return nil, err
			}
			out = append(out, datakitCompiledPattern{
				pattern: args[0],
				matcher: matcher,
			})
		}
	}

	set, err := buildDatakitMatcherSet(out)
	if err != nil {
		return nil, err
	}

	return &datakitCompiledPipeline{
		patterns: out,
		set:      set,
	}, nil
}

func compileDatakitPattern(pattern string, patterns map[string]string) (*GrokRegexp, error) {
	snapshot := make(map[string]string, len(patterns))
	for k, v := range patterns {
		snapshot[k] = v
	}

	denorm, errs := DenormalizePatternsFromMap(snapshot)
	if len(errs) != 0 {
		return nil, fmt.Errorf("denormalize %q: %v", pattern, errs)
	}

	return CompilePattern(pattern, PatternStorage{denorm})
}

func matchDatakitExample(name string, collector string, line string, pipeline *datakitCompiledPipeline) (datakitMatchedFixture, bool, error) {
	idx, _, g, err := firstMatchingPattern(line, pipeline)
	if err != nil {
		return datakitMatchedFixture{}, false, err
	}
	if idx < 0 {
		return datakitMatchedFixture{}, false, nil
	}

	return datakitMatchedFixture{
		name:      name,
		collector: collector,
		pattern:   pipeline.patterns[idx].pattern,
		line:      line,
		matcher:   g,
	}, true, nil
}

func firstMatchingPattern(line string, pipeline *datakitCompiledPipeline) (int, []string, *GrokRegexp, error) {
	if pipeline == nil || pipeline.set == nil {
		return -1, nil, nil, nil
	}

	idx, ret, err := pipeline.set.runFirstIndex(line, true)
	if err == ErrMismatch {
		return -1, nil, nil, nil
	}
	if err != nil {
		return -1, nil, nil, err
	}
	return idx, ret, pipeline.patterns[idx].matcher, nil
}

func buildDatakitMatcherSet(patterns []datakitCompiledPattern) (*MatcherSet, error) {
	items := make([]MatcherSetPattern, 0, len(patterns))
	for idx, pattern := range patterns {
		items = append(items, MatcherSetPattern{
			ID:      strconv.Itoa(idx),
			Matcher: pattern.matcher,
		})
	}
	return NewMatcherSet(items)
}

func BenchmarkDatakitPipelineDispatch(b *testing.B) {
	cases := loadDatakitFixtureCases(b)
	for _, c := range cases {
		for pipelineName, script := range c.Pipelines {
			compiled, err := compileDatakitPipeline(script)
			if err != nil {
				b.Fatalf("%s/%s compile pipeline: %v", c.Collector, pipelineName, err)
			}
			if len(compiled.patterns) < 2 {
				continue
			}

			for _, examples := range c.Examples {
				for _, line := range examples {
					name := sanitizeFixtureName(c.Collector + "/" + pipelineName)
					b.Run(name, func(b *testing.B) {
						b.Run("matcher_set", func(b *testing.B) {
							b.ReportAllocs()
							for i := 0; i < b.N; i++ {
								_, _, err := compiled.set.runFirstIndex(line, true)
								if err != nil {
									b.Fatal(err)
								}
							}
						})
						b.Run("matcher_set_reuse", func(b *testing.B) {
							buf := make([]string, 0, compiled.set.MatchCount())
							b.ReportAllocs()
							for i := 0; i < b.N; i++ {
								_, _, err := compiled.set.runFirstIndexTo(line, true, buf)
								if err != nil {
									b.Fatal(err)
								}
							}
						})
						b.Run("manual_loop", func(b *testing.B) {
							b.ReportAllocs()
							for i := 0; i < b.N; i++ {
								found := false
								for _, pattern := range compiled.patterns {
									ret, err := pattern.matcher.Run(line, true)
									if err == nil {
										if len(ret) == 0 {
											b.Fatal("empty result")
										}
										found = true
										break
									}
									if err != ErrMismatch {
										b.Fatal(err)
									}
								}
								if !found {
									b.Fatal("expected match")
								}
							}
						})
					})
					goto nextPipeline
				}
			}
		nextPipeline:
		}
	}
}

func extractPipelineQuotedArgs(line string) ([]string, error) {
	args := make([]string, 0, 2)
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"', '\'':
			quote := line[i]
			j := i + 1
			for j < len(line) {
				if line[j] == '\\' {
					j += 2
					continue
				}
				if line[j] == quote {
					break
				}
				j++
			}
			if j >= len(line) {
				return nil, fmt.Errorf("unterminated quoted arg: %s", line)
			}
			raw := line[i : j+1]
			value, err := unquotePipelineArg(raw)
			if err != nil {
				return nil, err
			}
			args = append(args, value)
			i = j
		}
	}
	return args, nil
}

func unquotePipelineArg(raw string) (string, error) {
	if len(raw) < 2 {
		return "", fmt.Errorf("invalid quoted arg: %q", raw)
	}
	if raw[0] == '"' {
		return strconv.Unquote(raw)
	}

	var b strings.Builder
	b.Grow(len(raw) - 2)
	for i := 1; i < len(raw)-1; i++ {
		if raw[i] == '\\' && i+1 < len(raw)-1 {
			i++
		}
		b.WriteByte(raw[i])
	}
	return b.String(), nil
}

func sanitizeFixtureName(name string) string {
	replacer := strings.NewReplacer(" ", "_", "\t", "_", "\n", "_")
	return replacer.Replace(name)
}
