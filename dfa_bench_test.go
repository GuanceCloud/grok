package grok

import (
	"strings"
	"testing"
)

func runBenchBothEngines(b *testing.B, name string, fn func(b *testing.B)) {
	b.Run(name+"/Stdlib", func(b *testing.B) {
		SetDFAEngineEnabled(false)
		defer SetDFAEngineEnabled(true)
		fn(b)
	})
	b.Run(name+"/LazyDFA", func(b *testing.B) {
		SetDFAEngineEnabled(true)
		fn(b)
	})
}

func BenchmarkCompareCore(b *testing.B) {
	store := PatternStorage{defalutDenormalizedPatterns}

	apacheMatcher, err := CompilePattern("%{COMMONAPACHELOG}", store)
	if err != nil {
		b.Fatal(err)
	}
	apacheLine := `127.0.0.1 - - [23/Apr/2014:22:58:32 +0200] "GET /index.php HTTP/1.1" 404 207`

	runBenchBothEngines(b, "RunCommonApacheLog", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ret, runErr := apacheMatcher.Run(apacheLine, true)
			if runErr != nil || len(ret) == 0 {
				b.Fatal(runErr)
			}
		}
	})

	runBenchBothEngines(b, "RunCommonApacheLogParallel", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				ret, runErr := apacheMatcher.Run(apacheLine, true)
				if runErr != nil || len(ret) == 0 {
					b.Fatal(runErr)
				}
			}
		})
	})

	nginxMatcher, err := CompilePattern(
		`%{NOTSPACE:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \[%{HTTPDATE:time}\] "%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}" %{INT:status_code} %{INT:bytes}`,
		store,
	)
	if err != nil {
		b.Fatal(err)
	}
	nginxLine := `127.0.0.1 - admin [23/Apr/2014:22:58:32 +0200] "GET /index.php?a=1 HTTP/1.1" 404 207`
	runBenchBothEngines(b, "RunNginxAccess", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ret, runErr := nginxMatcher.Run(nginxLine, true)
			if runErr != nil || len(ret) == 0 {
				b.Fatal(runErr)
			}
		}
	})

	istioMatcher, err := CompilePattern(
		`\[%{TIMESTAMP_ISO8601:start_time}\] "%{GREEDYDATA:http_method} %{GREEDYDATA:http_path} %{GREEDYDATA:protocol}" %{GREEDYDATA:response_code} %{GREEDYDATA:response_flags} %{GREEDYDATA:response_code_details} %{GREEDYDATA:connection_termination_details} "%{GREEDYDATA:upstream_transport_failure_reason}" %{GREEDYDATA:bytes_received} %{GREEDYDATA:bytes_sent} %{GREEDYDATA:duration} %{GREEDYDATA:resp_upstream_service_time} "%{GREEDYDATA:req_x_forwarded_for}" "%{GREEDYDATA:req_user_agent}" "%{GREEDYDATA:req_x_request_id}" "%{GREEDYDATA:req_authority}" "%{GREEDYDATA:upstream_host}" %{GREEDYDATA:upstream_cluster} %{GREEDYDATA:upstream_local_address} %{GREEDYDATA:downstream_local_address} %{GREEDYDATA:downstream_remote_address} %{GREEDYDATA:requested_server_name} %{GREEDYDATA:route_name}`,
		store,
	)
	if err != nil {
		b.Fatal(err)
	}
	istioLine := `[2026-06-02T23:51:30.123Z] "GET /api/v1/query?x=1 HTTP/1.1" 200 - via_upstream - "-" 0 1234 12000 11 "10.0.0.1" "curl/8.0" "req-1" "example.com" "10.0.0.2:8080" outbound|8080||svc.ns.svc.cluster.local 10.0.0.3:39000 10.0.0.4:8080 10.0.0.5:56789 - default`
	runBenchBothEngines(b, "RunAmbiguousIstioAccess", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ret, runErr := istioMatcher.Run(istioLine, true)
			if runErr != nil || len(ret) == 0 {
				b.Fatal(runErr)
			}
		}
	})

	eachMatcher, err := CompilePattern("%{INT:A:int} %{WORD:B:bool} %{BASE10NUM:C:float}", store)
	if err != nil {
		b.Fatal(err)
	}
	runBenchBothEngines(b, "RunEach", func(b *testing.B) {
		var sinkInt int64
		var sinkFloat float64
		var sinkBool bool
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			runErr := eachMatcher.RunEach("1 true 1.1", true, func(_ int, _ string, raw string, kind ValueKind) bool {
				switch kind {
				case ValueKindInt:
					sinkInt += ParseInt(raw)
				case ValueKindFloat:
					sinkFloat += ParseFloat(raw)
				case ValueKindBool:
					sinkBool = ParseBool(raw)
				}
				return true
			})
			if runErr != nil {
				b.Fatal(runErr)
			}
		}
		_, _, _ = sinkInt, sinkFloat, sinkBool
	})

	pipeMatcher, err := CompilePattern(
		`%{IPORHOST:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \[%{HTTPDATE:time}\] "%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}" %{INT:status_code:int} %{INT:bytes:int}`,
		store,
	)
	if err != nil {
		b.Fatal(err)
	}
	pipeLine := `10.0.0.8 - - [22/Apr/2026:10:11:12 +0800] "GET /api/orders?id=42 HTTP/1.1" 200 532`
	runBenchBothEngines(b, "RunEachPipelineAccess", func(b *testing.B) {
		var sinkInt int64
		var sinkLen int
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			runErr := pipeMatcher.RunEach(pipeLine, true, func(_ int, _ string, raw string, kind ValueKind) bool {
				if kind == ValueKindInt {
					sinkInt += ParseInt(raw)
				} else {
					sinkLen += len(raw)
				}
				return true
			})
			if runErr != nil {
				b.Fatal(runErr)
			}
		}
		_, _ = sinkInt, sinkLen
	})
}

func BenchmarkCompareCommonComposedWithTypeInfo(b *testing.B) {
	fixtures := loadCommonPatternFixtures(b)
	for _, fixture := range fixtures {
		fixture := fixture
		runBenchBothEngines(b, fixture.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ret, err := fixture.matcher.RunWithTypeInfo(fixture.line, true)
				if err != nil || len(ret) == 0 {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCompareOfficialLogCases(b *testing.B) {
	fixtures := loadOfficialLogFixtures(b)
	for _, fixture := range fixtures {
		fixture := fixture
		runBenchBothEngines(b, fixture.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ret, err := fixture.matcher.Run(fixture.line, true)
				if err != nil || len(ret) == 0 {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCompareDatakitFixtures(b *testing.B) {
	fixtures, _ := loadMatchedDatakitFixtures(b)
	for _, fixture := range fixtures {
		fixture := fixture
		runBenchBothEngines(b, fixture.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ret, err := fixture.matcher.Run(fixture.line, true)
				if err != nil || len(ret) == 0 {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkCompare16KiBJavaStacktrace measures 16 KiB multiline Java stacktrace
// Mismatch & Match workloads across heavy unanchored Grok patterns.
func BenchmarkCompare16KiBJavaStacktrace(b *testing.B) {
	store := PatternStorage{defalutDenormalizedPatterns}

	frame := "\n\tat com.example.checkout.OrderExecutionService.processPayment(OrderExecutionService.java:248)"
	stack16K := "java.lang.IllegalStateException: downstream inventory service timed out after 3000ms" +
		strings.Repeat(frame, (16*1024)/len(frame)+1)

	cases := []struct {
		name      string
		pattern   string
		line      string
		wantMatch bool
	}{
		{
			name:      "COMMONAPACHELOG_mismatch_16k",
			pattern:   `%{COMMONAPACHELOG}`,
			line:      stack16K,
			wantMatch: false,
		},
		{
			name:      "COMMONAPACHELOG_match_16k_prefix",
			pattern:   `%{COMMONAPACHELOG}`,
			line:      stack16K + "\n" + `127.0.0.1 - frank [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.0" 200 2326`,
			wantMatch: true,
		},
		{
			name:      "IPV6_mismatch_16k",
			pattern:   `%{IPV6:ip}`,
			line:      stack16K,
			wantMatch: false,
		},
		{
			name:      "IPV6_match_16k_prefix",
			pattern:   `%{IPV6:ip}`,
			line:      stack16K + "\nclient=2001:0db8:85a3:0000:0000:8a2e:0370:7334",
			wantMatch: true,
		},
		{
			name:      "UnanchoredMultiDATA_mismatch_16k",
			pattern:   `%{DATA:k1}=%{DATA:v1} %{DATA:k2}=%{DATA:v2} status=%{INT:status:int} latency=%{NUMBER:lat:float}ms`,
			line:      stack16K,
			wantMatch: false,
		},
		{
			name:      "UnanchoredMultiDATA_match_16k_prefix",
			pattern:   `%{DATA:k1}=%{DATA:v1} %{DATA:k2}=%{DATA:v2} status=%{INT:status:int} latency=%{NUMBER:lat:float}ms`,
			line:      stack16K + "\nsvc=checkout host=api-01 status=500 latency=12.4ms",
			wantMatch: true,
		},
		{
			name:      "COMBINEDAPACHELOG_mismatch_16k",
			pattern:   `%{COMBINEDAPACHELOG}`,
			line:      stack16K,
			wantMatch: false,
		},
		{
			name:      "COMBINEDAPACHELOG_match_16k_prefix",
			pattern:   `%{COMBINEDAPACHELOG}`,
			line:      stack16K + "\n" + `127.0.0.1 - frank [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.0" 200 2326 "http://www.example.com/start.html" "Mozilla/4.08"`,
			wantMatch: true,
		},
	}

	for _, tc := range cases {
		tc := tc
		matcher, err := CompilePattern(tc.pattern, store)
		if err != nil {
			b.Fatalf("%s compile: %v", tc.name, err)
		}
		// Verify parity between both engines before benchmarking.
		want := matcher.re.FindStringSubmatchIndex(tc.line)
		got, _ := matcher.findSubmatchIndexWithRoute(tc.line)
		if !intSlicesEqual(want, got) {
			b.Fatalf("%s parity mismatch: want=%v got=%v", tc.name, want, got)
		}
		if tc.wantMatch && len(want) == 0 {
			b.Fatalf("%s expected match", tc.name)
		}
		if !tc.wantMatch && len(want) != 0 {
			b.Fatalf("%s expected mismatch, got %v", tc.name, want)
		}

		runBenchBothEngines(b, tc.name, func(b *testing.B) {
			buf := make([]string, 0, matcher.MatchCount())
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, runErr := matcher.RunTo(tc.line, true, buf)
				if tc.wantMatch && runErr != nil {
					b.Fatal(runErr)
				}
				if !tc.wantMatch && runErr != ErrMismatch {
					b.Fatalf("expected ErrMismatch, got %v", runErr)
				}
			}
		})
	}
}
