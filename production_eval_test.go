package grok

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
)

type prodEvalCase struct {
	category  string
	name      string
	patterns  map[string]string
	pattern   string
	lines     []string       // positive lines (must match)
	negatives []string       // negative / corrupted / edge lines (must mismatch or match parity)
	wantTyped map[string]any // expected typed field values on lines[0] (verified with trimSpace=true)
	wantTypes map[string]ValueKind
}

func loadProductionEvalCases() []prodEvalCase {
	return []prodEvalCase{
		// =====================================================================
		// 1. Linux / OS System Logs
		// =====================================================================
		{
			category: "system",
			name:     "linux_sshd_accepted_ipv4",
			pattern:  `^%{SYSLOGTIMESTAMP:timestamp} %{SYSLOGHOST:host} sshd\[%{POSINT:pid:int}\]: Accepted %{WORD:auth_method} for %{USER:user} from %{IP:client_ip} port %{POSINT:port:int} %{WORD:proto}(?:: %{WORD:key_type} %{NOTSPACE:fingerprint})?$`,
			lines: []string{
				`Dec 28 08:15:30 prod-bastion-01 sshd[4821]: Accepted publickey for ops_admin from 10.24.5.18 port 54321 ssh2: ED25519 SHA256:abcdef0123456789+/XYZ`,
				`Dec  5 08:15:30 prod-bastion-01 sshd[912]: Accepted password for deploy from 192.168.10.2 port 40001 ssh2`,
			},
			negatives: []string{
				`Dec 28 08:15:30 prod-bastion-01 sshd[4821]: Connection closed by 10.24.5.18 port 54321`,
				`Dec 28 08:15:30 prod-bastion-01 sshd[abc]: Accepted publickey for ops from 10.24.5.18 port 54321 ssh2`,
			},
			wantTyped: map[string]any{
				"pid":         int64(4821),
				"auth_method": "publickey",
				"user":        "ops_admin",
				"client_ip":   "10.24.5.18",
				"port":        int64(54321),
				"proto":       "ssh2",
			},
		},
		{
			category: "system",
			name:     "linux_sshd_failed_ipv6",
			pattern:  `^%{SYSLOGTIMESTAMP:timestamp} %{SYSLOGHOST:host} sshd\[%{POSINT:pid:int}\]: Failed %{WORD:auth_method} for (?:invalid user )?%{USER:user} from %{IP:client_ip} port %{POSINT:port:int} %{WORD:proto}$`,
			lines: []string{
				`Dec 28 08:16:02 prod-bastion-01 sshd[4829]: Failed password for invalid user root_test from 2001:db8:85a3::8a2e:370:7334 port 61204 ssh2`,
				`Dec 28 08:16:03 prod-bastion-01 sshd[4830]: Failed password for ubuntu from ::1 port 33210 ssh2`,
			},
			negatives: []string{
				`Dec 28 08:16:02 prod-bastion-01 sshd[4829]: Accepted password for ubuntu from ::1 port 33210 ssh2`,
			},
			wantTyped: map[string]any{
				"pid":       int64(4829),
				"user":      "root_test",
				"client_ip": "2001:db8:85a3::8a2e:370:7334",
				"port":      int64(61204),
			},
		},
		{
			category: "system",
			name:     "linux_systemd_service_exit",
			pattern:  `^%{SYSLOGTIMESTAMP:timestamp} %{SYSLOGHOST:host} systemd\[%{POSINT:pid:int}\]: %{NOTSPACE:unit}: Main process exited, code=%{WORD:code}, status=%{INT:status:int}/%{WORD:signal}(?: cpu=%{NUMBER:cpu_sec:float}s)?$`,
			lines: []string{
				`Dec 28 08:20:11 node-03 systemd[1]: datakit.service: Main process exited, code=killed, status=9/KILL cpu=142.875s`,
				`Dec 28 08:20:12 node-03 systemd[1]: nginx.service: Main process exited, code=exited, status=1/FAILURE`,
			},
			wantTyped: map[string]any{
				"pid":     int64(1),
				"unit":    "datakit.service",
				"status":  int64(9),
				"signal":  "KILL",
				"cpu_sec": float64(142.875),
			},
		},
		{
			category: "system",
			name:     "linux_kernel_oom_killer",
			pattern:  `^\[%{SPACE}%{NUMBER:uptime_sec:float}\] Out of memory: Killed process %{POSINT:pid:int} \(%{DATA:proc}\) total-vm:%{INT:total_vm_kb:int}kB, anon-rss:%{INT:anon_rss_kb:int}kB, file-rss:%{INT:file_rss_kb:int}kB, shmem-rss:%{INT:shmem_rss_kb:int}kB, UID:%{INT:uid:int} pgtables:%{INT:pgtables_kb:int}kB oom_score_adj:%{INT:oom_score_adj:int}$`,
			lines: []string{
				`[ 123456.789012] Out of memory: Killed process 4219 (java) total-vm:8192000kB, anon-rss:4096000kB, file-rss:128kB, shmem-rss:0kB, UID:1000 pgtables:8192kB oom_score_adj:200`,
				`[98.120000] Out of memory: Killed process 88 (python3) total-vm:512000kB, anon-rss:256000kB, file-rss:0kB, shmem-rss:16kB, UID:0 pgtables:512kB oom_score_adj:-1000`,
			},
			wantTyped: map[string]any{
				"uptime_sec":    float64(123456.789012),
				"pid":           int64(4219),
				"proc":          "java",
				"total_vm_kb":   int64(8192000),
				"anon_rss_kb":   int64(4096000),
				"uid":           int64(1000),
				"oom_score_adj": int64(200),
			},
		},
		{
			category: "system",
			name:     "linux_iptables_netfilter_drop",
			pattern:  `%{SYSLOGTIMESTAMP:timestamp} %{SYSLOGHOST:host} kernel: \[%{SPACE}%{NUMBER:uptime:float}\] IPTABLES_DROP: IN=%{NOTSPACE:in_iface} OUT=%{DATA:out_iface} SRC=%{IP:src_ip} DST=%{IP:dst_ip} LEN=%{INT:pkt_len:int} TOS=%{BASE16NUM:tos:int} TTL=%{INT:ttl:int} ID=%{INT:pkt_id:int} PROTO=%{WORD:proto} SPT=%{INT:src_port:int} DPT=%{INT:dst_port:int} WINDOW=%{INT:window:int}`,
			lines: []string{
				`Dec 28 08:22:01 fw-edge-01 kernel: [ 4512.331004] IPTABLES_DROP: IN=eth0 OUT= SRC=198.51.100.24 DST=10.0.0.5 LEN=60 TOS=0x10 TTL=64 ID=54321 PROTO=TCP SPT=51234 DPT=443 WINDOW=64240 SYN`,
			},
			wantTyped: map[string]any{
				"uptime":   float64(4512.331004),
				"src_ip":   "198.51.100.24",
				"dst_ip":   "10.0.0.5",
				"pkt_len":  int64(60),
				"tos":      int64(0x10),
				"ttl":      int64(64),
				"src_port": int64(51234),
				"dst_port": int64(443),
				"window":   int64(64240),
			},
		},
		{
			category: "system",
			name:     "linux_auditd_syscall",
			pattern:  `^type=%{WORD:audit_type} msg=audit\(%{NUMBER:epoch:float}:%{INT:serial:int}\): arch=%{WORD:arch} syscall=%{INT:syscall:int} success=%{WORD:success} exit=%{INT:exit_code:int} ppid=%{INT:ppid:int} pid=%{INT:pid:int} auid=%{INT:auid:int} uid=%{INT:uid:int} gid=%{INT:gid:int} comm="%{DATA:comm}" exe="%{DATA:exe}"`,
			lines: []string{
				`type=SYSCALL msg=audit(1735372800.123:4567): arch=c000003e syscall=59 success=yes exit=0 ppid=1001 pid=2002 auid=1000 uid=0 gid=0 comm="sudo" exe="/usr/bin/sudo" key="priv_esc"`,
			},
			wantTyped: map[string]any{
				"audit_type": "SYSCALL",
				"epoch":      float64(1735372800.123),
				"serial":     int64(4567),
				"syscall":    int64(59),
				"exit_code":  int64(0),
				"pid":        int64(2002),
				"uid":        int64(0),
				"comm":       "sudo",
			},
		},
		{
			category: "system",
			name:     "linux_sudo_command",
			pattern:  `^%{SYSLOGTIMESTAMP:timestamp} %{SYSLOGHOST:host} sudo:%{SPACE}%{USER:actor} : TTY=%{NOTSPACE:tty} ; PWD=%{NOTSPACE:pwd} ; USER=%{USER:target_user} ; COMMAND=%{GREEDYDATA:cmd}$`,
			lines: []string{
				`Dec 28 08:25:00 app-01 sudo:   deploy : TTY=pts/0 ; PWD=/opt/service ; USER=root ; COMMAND=/usr/bin/systemctl restart api-gateway`,
			},
			wantTyped: map[string]any{
				"actor":       "deploy",
				"tty":         "pts/0",
				"pwd":         "/opt/service",
				"target_user": "root",
				"cmd":         "/usr/bin/systemctl restart api-gateway",
			},
		},
		{
			category: "system",
			name:     "linux_cron_job",
			pattern:  `^%{SYSLOGTIMESTAMP:timestamp} %{SYSLOGHOST:host} CRON\[%{POSINT:pid:int}\]: \(%{USER:user}\) CMD \(%{GREEDYDATA:cmd}\)$`,
			lines: []string{
				`Dec 28 08:30:01 batch-01 CRON[19283]: (root) CMD (/usr/local/bin/backup.sh --bucket=prod-logs >> /var/log/backup.log 2>&1)`,
			},
			wantTyped: map[string]any{
				"pid":  int64(19283),
				"user": "root",
			},
		},
		{
			category: "system",
			name:     "syslog_rfc5424_structured_cjk",
			pattern:  `^<%{INT:pri:int}>%{INT:version:int} %{TIMESTAMP_ISO8601:timestamp} %{SYSLOGHOST:host} %{NOTSPACE:app} %{INT:pid:int} %{NOTSPACE:msgid} \[meta sequenceId="%{INT:seq:int}" retry="%{WORD:retry:bool}" latency="%{NUMBER:latency_ms:float}"\] %{GREEDYDATA:msg}$`,
			lines: []string{
				`<165>1 2026-12-28T08:15:30.123Z prod-web-01 auth-svc 8821 ID47 [meta sequenceId="42" retry="true" latency="12.5"] 用户 管理员 登录成功`,
			},
			wantTyped: map[string]any{
				"pri":        int64(165),
				"version":    int64(1),
				"pid":        int64(8821),
				"seq":        int64(42),
				"retry":      true,
				"latency_ms": float64(12.5),
				"msg":        "用户 管理员 登录成功",
			},
		},

		// =====================================================================
		// 2. Cloud-Native / K8s / Service Mesh / Reverse Proxy / CDN Logs
		// =====================================================================
		{
			category: "cloud_native",
			name:     "k8s_cri_container_log",
			pattern:  `^%{TIMESTAMP_ISO8601:timestamp} %{WORD:stream} %{WORD:flag} %{GREEDYDATA:payload}$`,
			lines: []string{
				`2026-12-28T08:00:01.123456789Z stderr F {"level":"error","service":"checkout","msg":"db pool exhausted"}`,
				`2026-12-28T08:00:01.123456789Z stdout P partial line chunk without newline`,
			},
			wantTyped: map[string]any{
				"stream": "stderr",
				"flag":   "F",
			},
		},
		{
			category: "cloud_native",
			name:     "k8s_kubelet_glog",
			pattern:  `^(?P<severity>[IWEF])(?P<mmdd>\d{4}) %{TIME:time}%{SPACE}%{POSINT:pid:int} %{NOTSPACE:file}:%{POSINT:line:int}\] %{GREEDYDATA:msg}$`,
			lines: []string{
				`E1228 08:00:01.123456    1842 pod_workers.go:1298] "Error syncing pod, skipping" err="failed to StartContainer" pod="prod/checkout-7d9f"`,
				`I1228 08:00:02.000100 1842 kubelet_node_status.go:70] "Attempting to register node" node="worker-04"`,
			},
			wantTyped: map[string]any{
				"severity": "E",
				"pid":      int64(1842),
				"file":     "pod_workers.go",
				"line":     int64(1298),
			},
		},
		{
			category: "cloud_native",
			name:     "envoy_access_typed",
			pattern:  `^\[%{TIMESTAMP_ISO8601:timestamp}\] "%{WORD:method} %{NOTSPACE:path} %{NOTSPACE:protocol}" %{INT:status_code:int} %{NOTSPACE:response_flags} %{INT:bytes_received:int} %{INT:bytes_sent:int} %{INT:duration_ms:int} (?:%{INT:upstream_ms:int}|-) "%{DATA:xff}" "%{DATA:ua}" "%{NOTSPACE:req_id}" "%{NOTSPACE:authority}" "%{NOTSPACE:upstream_host}"$`,
			lines: []string{
				`[2026-12-28T08:00:01.123Z] "POST /api/v1/orders?tenant=cn HTTP/2" 201 - 512 1024 38 35 "10.0.0.1" "grpc-go/1.62" "req-99182" "orders.prod.svc" "10.244.2.15:8080"`,
				`[2026-12-28T08:00:02.456Z] "GET /healthz HTTP/1.1" 503 UF 0 95 1002 - "-" "kube-probe/1.30" "req-99183" "orders.prod.svc" "-"`,
			},
			wantTyped: map[string]any{
				"method":         "POST",
				"status_code":    int64(201),
				"bytes_received": int64(512),
				"bytes_sent":     int64(1024),
				"duration_ms":    int64(38),
				"upstream_ms":    int64(35),
			},
		},
		{
			category: "cloud_native",
			name:     "haproxy_http_typed",
			patterns: map[string]string{
				"HAPROXYDATE": `%{MONTHDAY}/%{MONTH}/%{YEAR}:%{TIME}`,
			},
			pattern: `%{SYSLOGTIMESTAMP:syslog_ts} %{SYSLOGHOST:host} haproxy\[%{POSINT:pid:int}\]: %{IP:client_ip}:%{INT:client_port:int} \[%{HAPROXYDATE:accept_date}\] %{NOTSPACE:frontend} %{NOTSPACE:backend}/%{NOTSPACE:server} %{INT:tr:int}/%{INT:tw:int}/%{INT:tc:int}/%{INT:tresp:int}/%{INT:ta:int} %{INT:status_code:int} %{INT:bytes_read:int} %{NOTSPACE:req_cookie} %{NOTSPACE:resp_cookie} %{NOTSPACE:term_state} %{INT:actconn:int}/%{INT:feconn:int}/%{INT:beconn:int}/%{INT:srvconn:int}/%{INT:retries:int} %{INT:srv_queue:int}/%{INT:backend_queue:int} "%{WORD:method} %{NOTSPACE:uri} %{NOTSPACE:http_ver}"`,
			lines: []string{
				`Dec 28 08:00:01 lb-01 haproxy[9012]: 10.20.30.40:54321 [28/Dec/2026:08:00:01.123] https-in~ app-back/web-02 0/0/1/15/16 200 4096 - - ---- 12/8/4/2/0 0/0 "POST /v1/pay HTTP/2.0"`,
			},
			wantTyped: map[string]any{
				"pid":         int64(9012),
				"client_ip":   "10.20.30.40",
				"client_port": int64(54321),
				"tresp":       int64(15),
				"ta":          int64(16),
				"status_code": int64(200),
				"bytes_read":  int64(4096),
				"actconn":     int64(12),
			},
		},
		{
			category: "cloud_native",
			name:     "aws_alb_access_typed",
			pattern:  `^%{WORD:proto} %{TIMESTAMP_ISO8601:timestamp} %{NOTSPACE:elb} %{IP:client_ip}:%{INT:client_port:int} %{IP:target_ip}:%{INT:target_port:int} %{NUMBER:req_proc_s:float} %{NUMBER:target_proc_s:float} %{NUMBER:resp_proc_s:float} %{INT:elb_status:int} %{INT:target_status:int} %{INT:recv_bytes:int} %{INT:sent_bytes:int} "%{WORD:method} %{NOTSPACE:url} %{NOTSPACE:http_ver}" "%{DATA:ua}" %{NOTSPACE:ssl_cipher} %{NOTSPACE:ssl_proto}$`,
			lines: []string{
				`https 2026-12-28T08:00:01.123456Z app/prod-alb/1234567890abcdef 203.0.113.5:51234 10.0.1.20:8080 0.001 0.042 0.000 200 200 512 2048 "GET https://api.example.com:443/v2/items?limit=20 HTTP/2.0" "Go-http-client/2.0" TLS_AES_128_GCM_SHA256 TLSv1.3`,
			},
			wantTyped: map[string]any{
				"client_port":   int64(51234),
				"target_port":   int64(8080),
				"req_proc_s":    float64(0.001),
				"target_proc_s": float64(0.042),
				"elb_status":    int64(200),
				"recv_bytes":    int64(512),
				"sent_bytes":    int64(2048),
			},
		},
		{
			category: "cloud_native",
			name:     "nginx_extended_upstream_typed",
			pattern:  `^%{IPORHOST:remote_addr} \[%{HTTPDATE:time_local}\] "%{WORD:method} %{NOTSPACE:uri} HTTP/%{NUMBER:http_ver:float}" %{INT:status:int} %{INT:bytes:int} rt=%{NUMBER:rt:float} uct="%{NUMBER:uct:float}" uht="%{NUMBER:uht:float}" urt="%{NUMBER:urt:float}" cache=%{WORD:cache} gzip_ratio=%{NUMBER:gzip_ratio:float} ssl=%{WORD:ssl:bool}$`,
			lines: []string{
				`10.0.12.9 [28/Dec/2026:08:00:01 +0800] "GET /api/dashboard/query?from=1700000000 HTTP/1.1" 200 18432 rt=0.142 uct="0.002" uht="0.140" urt="0.140" cache=MISS gzip_ratio=2.45 ssl=true`,
				`2001:db8::cafe [28/Dec/2026:08:00:02 +0800] "POST /v1/write HTTP/2.0" 204 0 rt=0.005 uct="0.001" uht="0.004" urt="0.004" cache=BYPASS gzip_ratio=1.00 ssl=false`,
			},
			wantTyped: map[string]any{
				"http_ver":   float64(1.1),
				"status":     int64(200),
				"bytes":      int64(18432),
				"rt":         float64(0.142),
				"uct":        float64(0.002),
				"urt":        float64(0.140),
				"gzip_ratio": float64(2.45),
				"ssl":        true,
			},
		},
		{
			category: "cloud_native",
			name:     "traefik_access_typed",
			pattern:  `^%{IPORHOST:client_ip} - %{NOTSPACE:user} \[%{HTTPDATE:ts}\] "%{WORD:method} %{NOTSPACE:path} HTTP/%{NUMBER:http_ver:float}" %{INT:status:int} %{INT:bytes:int} "%{DATA:referer}" "%{DATA:ua}" %{INT:req_count:int} "%{NOTSPACE:router}" "%{NOTSPACE:service}" %{INT:duration_ms:int}ms$`,
			lines: []string{
				`10.244.0.1 - - [28/Dec/2026:08:00:01 +0000] "GET /metrics HTTP/1.1" 200 9421 "-" "Prometheus/2.51.0" 10293 "prom-router@kubernetes" "http://10.244.3.7:9090" 4ms`,
			},
			wantTyped: map[string]any{
				"status":      int64(200),
				"bytes":       int64(9421),
				"req_count":   int64(10293),
				"duration_ms": int64(4),
			},
		},

		// =====================================================================
		// 3. Real Application Framework Logs (Java / Go / Python / Node / Rust)
		// =====================================================================
		{
			category: "app",
			name:     "java_spring_multiline_stacktrace_cjk",
			pattern:  `^%{TIMESTAMP_ISO8601:ts}%{SPACE}%{LOGLEVEL:level}%{SPACE}%{INT:pid:int} --- \[%{NOTSPACE:thread}\] %{NOTSPACE:logger}%{SPACE}:%{SPACE}%{DATA:summary}\n%{GREEDYLINES:stacktrace}$`,
			lines: []string{
				"2026-12-28 08:00:01.456 ERROR 18923 --- [http-nio-8080-exec-12] c.g.order.PaymentController : 订单支付超时: orderId=99812, amount=199.50\njava.net.SocketTimeoutException: Read timed out\n\tat java.base/sun.nio.ch.NioSocketImpl.timedRead(NioSocketImpl.java:283)\n\tat com.guance.order.PaymentClient.charge(PaymentClient.java:142)\nCaused by: java.io.IOException: upstream reset\n\t... 42 more",
			},
			wantTyped: map[string]any{
				"level":   "ERROR",
				"pid":     int64(18923),
				"thread":  "http-nio-8080-exec-12",
				"summary": "订单支付超时: orderId=99812, amount=199.50",
			},
		},
		{
			category: "app",
			name:     "jvm_g1gc_unified_typed",
			pattern:  `^\[%{TIMESTAMP_ISO8601:ts}\]\[%{LOGLEVEL:level}\]\[gc\] GC\(%{INT:gc_id:int}\) %{DATA:gc_cause} %{INT:before_mb:int}M->%{INT:after_mb:int}M\(%{INT:heap_mb:int}M\) %{NUMBER:pause_ms:float}ms$`,
			lines: []string{
				`[2026-12-28T08:00:01.234+0800][info][gc] GC(1284) Pause Young (Normal) (G1 Evacuation Pause) 2048M->512M(4096M) 18.452ms`,
			},
			wantTyped: map[string]any{
				"gc_id":     int64(1284),
				"before_mb": int64(2048),
				"after_mb":  int64(512),
				"heap_mb":   int64(4096),
				"pause_ms":  float64(18.452),
			},
		},
		{
			category: "app",
			name:     "go_slog_kv_typed_cjk",
			pattern:  `^time=%{TIMESTAMP_ISO8601:ts} level=%{LOGLEVEL:level} msg="%{DATA:msg}" db\.rows=%{INT:rows:int} duration_ms=%{NUMBER:duration_ms:float} retry=%{WORD:retry:bool} cached=%{WORD:cached:bool} trace_id=%{NOTSPACE:trace_id}$`,
			lines: []string{
				`time=2026-12-28T08:00:01.123+08:00 level=WARN msg="慢查询告警: 扫描行数过多" db.rows=15000 duration_ms=342.75 retry=false cached=true trace_id=4bf92f3577b34da6a3ce929d0e0e4736`,
			},
			wantTyped: map[string]any{
				"level":       "WARN",
				"msg":         "慢查询告警: 扫描行数过多",
				"rows":        int64(15000),
				"duration_ms": float64(342.75),
				"retry":       false,
				"cached":      true,
			},
		},
		{
			category: "app",
			name:     "go_gin_access_typed",
			patterns: map[string]string{
				"GINTIME": `%{YEAR}/%{MONTHNUM}/%{MONTHDAY} - %{TIME}`,
			},
			pattern: `^\[GIN\] %{GINTIME:ts} \|%{SPACE}%{INT:status:int}%{SPACE}\|%{SPACE}%{NUMBER:latency:float}(?P<unit>[a-zµ]+)%{SPACE}\|%{SPACE}%{IPORHOST:client_ip}%{SPACE}\|%{SPACE}%{WORD:method}%{SPACE}"%{NOTSPACE:path}"$`,
			lines: []string{
				`[GIN] 2026/12/28 - 08:00:01 | 200 |   12.456ms |   10.0.0.8 | GET      "/api/v1/orders?page=1"`,
				`[GIN] 2026/12/28 - 08:00:02 | 500 |  145.2ms | 2001:db8::5 | POST     "/api/v1/checkout"`,
			},
			wantTyped: map[string]any{
				"status":    int64(200),
				"latency":   float64(12.456),
				"unit":      "ms",
				"client_ip": "10.0.0.8",
				"method":    "GET",
			},
		},
		{
			category: "app",
			name:     "python_django_traceback_multiline",
			pattern:  `^%{TIMESTAMP_ISO8601:ts} %{LOGLEVEL:level} \[pid:%{INT:pid:int}\] %{NOTSPACE:module} status=%{INT:status:int} %{DATA:msg}\n%{GREEDYLINES:traceback}$`,
			lines: []string{
				"2026-12-28 08:00:01,512 ERROR [pid:7741] django.request status=500 Internal Server Error: /api/profile\nTraceback (most recent call last):\n  File \"/app/views.py\", line 84, in get_profile\n    return data['user_id']\nKeyError: 'user_id'",
			},
			wantTyped: map[string]any{
				"level":  "ERROR",
				"pid":    int64(7741),
				"status": int64(500),
			},
		},
		{
			category: "app",
			name:     "python_celery_task_typed",
			pattern:  `^\[%{TIMESTAMP_ISO8601:ts}: %{LOGLEVEL:level}/ForkPoolWorker-%{INT:worker_id:int}\] Task %{NOTSPACE:task_name}\[%{UUID:task_id}\] succeeded in %{NUMBER:duration_s:float}s: %{GREEDYDATA:result}$`,
			lines: []string{
				`[2026-12-28 08:00:01,234: INFO/ForkPoolWorker-8] Task billing.charge[a1b2c3d4-e5f6-7890-abcd-ef1234567890] succeeded in 0.4123s: {'ok': True}`,
			},
			wantTyped: map[string]any{
				"worker_id":  int64(8),
				"task_name":  "billing.charge",
				"task_id":    "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
				"duration_s": float64(0.4123),
			},
		},
		{
			category: "app",
			name:     "nodejs_express_winston_typed",
			pattern:  `^%{TIMESTAMP_ISO8601:ts} \[%{LOGLEVEL:level}\] %{WORD:method} %{NOTSPACE:path} status=%{INT:status:int} len=%{INT:content_len:int} rt=%{NUMBER:resp_ms:float}ms auth=%{WORD:authenticated:bool}$`,
			lines: []string{
				`2026-12-28T08:00:01.999Z [info] POST /graphql status=200 len=3842 rt=24.85ms auth=true`,
				`2026-12-28T08:00:02.100Z [warn] GET /admin status=401 len=128 rt=1.02ms auth=false`,
			},
			wantTyped: map[string]any{
				"status":        int64(200),
				"content_len":   int64(3842),
				"resp_ms":       float64(24.85),
				"authenticated": true,
			},
		},
		{
			category: "app",
			name:     "rust_tracing_typed",
			pattern:  `^%{TIMESTAMP_ISO8601:ts}%{SPACE}%{LOGLEVEL:level} %{NOTSPACE:target}: %{DATA:msg} pool_size=%{INT:pool_size:int} hit_rate=%{NUMBER:hit_rate:float} active=%{WORD:active:bool}$`,
			lines: []string{
				`2026-12-28T08:00:01.123456Z  WARN hyper_util::client::legacy::pool: idle interval expired pool_size=64 hit_rate=0.982 active=true`,
			},
			wantTyped: map[string]any{
				"level":     "WARN",
				"pool_size": int64(64),
				"hit_rate":  float64(0.982),
				"active":    true,
			},
		},

		// =====================================================================
		// 4. Databases, Caches & Analytics Logs
		// =====================================================================
		{
			category: "database",
			name:     "mysql_slow_query_multiline_typed",
			pattern:  `^# Time: %{TIMESTAMP_ISO8601:ts}\n# User@Host: %{USER:user}\[%{USER}\] @%{SPACE}\[%{IP:client_ip}\]%{SPACE}Id:%{SPACE}%{INT:conn_id:int}\n# Query_time: %{NUMBER:query_time:float}%{SPACE}Lock_time: %{NUMBER:lock_time:float} Rows_sent: %{INT:rows_sent:int}%{SPACE}Rows_examined: %{INT:rows_examined:int}\n%{GREEDYLINES:sql}$`,
			lines: []string{
				"# Time: 2026-12-28T08:00:01.123456Z\n# User@Host: app[app] @  [10.0.1.5]  Id: 9921\n# Query_time: 2.345678  Lock_time: 0.000123 Rows_sent: 150  Rows_examined: 250000\nSET timestamp=1798444801;\nSELECT id, status FROM orders WHERE tenant_id = 42 ORDER BY created_at DESC LIMIT 150;",
			},
			wantTyped: map[string]any{
				"user":          "app",
				"client_ip":     "10.0.1.5",
				"conn_id":       int64(9921),
				"query_time":    float64(2.345678),
				"lock_time":     float64(0.000123),
				"rows_sent":     int64(150),
				"rows_examined": int64(250000),
			},
		},
		{
			category: "database",
			name:     "postgresql_duration_typed_cjk",
			pattern:  `^%{TIMESTAMP_ISO8601:ts} \[%{POSINT:pid:int}\] %{USER:user}@%{WORD:db} %{WORD:severity}:%{SPACE}duration: %{NUMBER:duration_ms:float} ms%{SPACE}statement: %{GREEDYDATA:sql}$`,
			lines: []string{
				`2026-12-28 08:00:01.123 [14520] billing@prod_db LOG:  duration: 42.315 ms  statement: SELECT * FROM invoices WHERE remark = '季度账单'`,
			},
			wantTyped: map[string]any{
				"pid":         int64(14520),
				"user":        "billing",
				"db":          "prod_db",
				"duration_ms": float64(42.315),
			},
		},
		{
			category: "database",
			name:     "clickhouse_query_typed",
			patterns: map[string]string{
				"CHDATE": `%{YEAR}\.%{MONTHNUM}\.%{MONTHDAY} %{TIME}`,
			},
			pattern: `^%{CHDATE:ts} \[ %{INT:thread_id:int} \] \{%{NOTSPACE:query_id}\} <%{WORD:level}> %{NOTSPACE:component}: Read %{INT:rows:int} rows, %{NUMBER:mib:float} MiB in %{NUMBER:elapsed_sec:float} sec\., %{INT:rows_per_sec:int} rows/sec\.$`,
			lines: []string{
				`2026.12.28 08:00:01.123456 [ 412 ] {q-9921-abcd} <Information> executeQuery: Read 1250000 rows, 98.45 MiB in 0.214567 sec., 5825686 rows/sec.`,
			},
			wantTyped: map[string]any{
				"thread_id":    int64(412),
				"rows":         int64(1250000),
				"mib":          float64(98.45),
				"elapsed_sec":  float64(0.214567),
				"rows_per_sec": int64(5825686),
			},
		},
		{
			category: "database",
			name:     "redis_rdb_save_typed",
			patterns: map[string]string{
				"REDISDATE": `%{MONTHDAY} %{MONTH} %{YEAR} %{TIME}`,
			},
			pattern: `^%{INT:pid:int}:%{WORD:role} %{REDISDATE:ts} \* %{INT:changes:int} changes in %{INT:window_sec:int} seconds\. Saving\.\.\. duration=%{NUMBER:save_sec:float}s$`,
			lines: []string{
				`28550:M 28 Dec 2026 08:00:01.012 * 10000 changes in 60 seconds. Saving... duration=1.245s`,
			},
			wantTyped: map[string]any{
				"pid":        int64(28550),
				"changes":    int64(10000),
				"window_sec": int64(60),
				"save_sec":   float64(1.245),
			},
		},
		{
			category: "database",
			name:     "mongodb_slow_op_typed",
			pattern:  `^%{TIMESTAMP_ISO8601:ts} %{WORD:severity} %{WORD:component} \[%{NOTSPACE:ctx}\] command %{NOTSPACE:ns} keysExamined:%{INT:keys_examined:int} docsExamined:%{INT:docs_examined:int} nreturned:%{INT:nreturned:int} reslen:%{INT:reslen:int} %{INT:duration_ms:int}ms$`,
			lines: []string{
				`2026-12-28T08:00:01.123+0800 I COMMAND [conn412] command shop.orders keysExamined:1200 docsExamined:50000 nreturned:20 reslen:4096 185ms`,
			},
			wantTyped: map[string]any{
				"keys_examined": int64(1200),
				"docs_examined": int64(50000),
				"nreturned":     int64(20),
				"reslen":        int64(4096),
				"duration_ms":   int64(185),
			},
		},
		{
			category: "database",
			name:     "elasticsearch_slow_typed",
			pattern:  `^\[%{TIMESTAMP_ISO8601:ts}\]\[%{LOGLEVEL:level}%{SPACE}\]\[i\.s\.s\.(?:query|fetch)%{SPACE}\] (?:\[%{HOSTNAME:node}\] )?\[%{NOTSPACE:index}\]\[%{INT:shard:int}\] took\[%{NOTSPACE:took_human}\], took_millis\[%{INT:took_millis:int}\], total_shards\[%{INT:total_shards:int}\]`,
			lines: []string{
				`[2026-12-28T08:00:01,123][WARN ][i.s.s.query] [es-data-01] [logs-2026.12][3] took[245.5ms], took_millis[245], total_shards[12], source[{"query":{"match_all":{}}}]`,
				`[2026-12-28T08:00:02,456][INFO ][i.s.s.fetch] [metrics-2026.12][0] took[15ms], took_millis[15], total_shards[5]`,
			},
			wantTyped: map[string]any{
				"level":        "WARN",
				"node":         "es-data-01",
				"shard":        int64(3),
				"took_millis":  int64(245),
				"total_shards": int64(12),
			},
		},

		// =====================================================================
		// 5. Security / DNS / WAF / Firewall Logs
		// =====================================================================
		{
			category: "security",
			name:     "coredns_query_ipv4_ipv6_typed",
			pattern:  `^\[%{LOGLEVEL:level}\] (?:%{IPV4:client_ip}|\[%{IPV6:client_ip}\]):%{INT:client_port:int} - %{INT:txid:int} "%{WORD:qtype} %{WORD:qclass} %{NOTSPACE:qname} %{WORD:proto} %{INT:req_bytes:int} %{WORD:dnssec_ok:bool} %{INT:buf_size:int}" %{WORD:rcode} %{NOTSPACE:flags} %{INT:resp_bytes:int} %{NUMBER:duration_s:float}s$`,
			lines: []string{
				`[INFO] 10.244.1.15:48291 - 51234 "A IN api.guance.com. udp 42 false 512" NOERROR qr,aa,rd 78 0.001234s`,
				`[INFO] [2001:db8::1]:5353 - 9912 "AAAA IN internal.svc.cluster.local. tcp 64 true 4096" NXDOMAIN qr,rd,ra 112 0.015600s`,
			},
			wantTyped: map[string]any{
				"client_ip":   "10.244.1.15",
				"client_port": int64(48291),
				"txid":        int64(51234),
				"req_bytes":   int64(42),
				"dnssec_ok":   false,
				"buf_size":    int64(512),
				"resp_bytes":  int64(78),
				"duration_s":  float64(0.001234),
			},
		},
		{
			category: "security",
			name:     "waf_modsecurity_sqli_alert_typed",
			pattern:  `^%{TIMESTAMP_ISO8601:ts} \[WAF\] client=%{IP:client_ip} rule_id=%{INT:rule_id:int} score=%{INT:score:int} blocked=%{WORD:blocked:bool} uri="%{DATA:uri}" payload="%{GREEDYDATA:payload}"$`,
			lines: []string{
				`2026-12-28T08:00:01Z [WAF] client=198.51.100.77 rule_id=942100 score=15 blocked=true uri="/login?u=admin" payload="' OR 1=1 -- \" <script>alert(1)</script> [a-z]+ (.*)"`,
			},
			wantTyped: map[string]any{
				"client_ip": "198.51.100.77",
				"rule_id":   int64(942100),
				"score":     int64(15),
				"blocked":   true,
			},
		},
		{
			category: "security",
			name:     "firewall_paloalto_traffic_typed",
			pattern:  `^%{TIMESTAMP_ISO8601:ts},TRAFFIC,%{WORD:subtype},%{IP:src_ip},%{IP:dst_ip},%{INT:src_port:int},%{INT:dst_port:int},%{WORD:proto},%{WORD:action},%{INT:bytes_sent:int},%{INT:bytes_recv:int},%{INT:elapsed_sec:int},%{NOTSPACE:rule_name}$`,
			lines: []string{
				`2026-12-28T08:00:01Z,TRAFFIC,end,10.1.2.3,203.0.113.99,51822,443,tcp,allow,1420,98304,12,allow-egress-https`,
				`2026-12-28T08:00:02Z,TRAFFIC,drop,198.51.100.9,10.1.2.3,44112,22,tcp,deny,60,0,0,deny-ssh-internet`,
			},
			wantTyped: map[string]any{
				"src_port":    int64(51822),
				"dst_port":    int64(443),
				"bytes_sent":  int64(1420),
				"bytes_recv":  int64(98304),
				"elapsed_sec": int64(12),
			},
		},
	}
}

func compileProdEvalFixture(t testing.TB, tc prodEvalCase) *GrokRegexp {
	t.Helper()
	pats := CopyDefalutPatterns()
	for k, v := range tc.patterns {
		pats[k] = v
	}
	denorm, errs := DenormalizePatternsFromMap(pats)
	if len(errs) != 0 {
		t.Fatalf("%s/%s denormalize: %v", tc.category, tc.name, errs)
	}
	g, err := CompilePattern(tc.pattern, PatternStorage{denorm})
	if err != nil {
		t.Fatalf("%s/%s compile: %v", tc.category, tc.name, err)
	}
	return g
}

// verifyAllAPIsParity checks byte-for-byte parity between Lazy DFA and Go stdlib regexp
// across Run, RunTo, RunWithTypeInfo, RunWithTypeInfoTo, RunEach, RunEachWithMeta,
// and GetValCastByName for both trimSpace=true and trimSpace=false.
func verifyAllAPIsParity(t *testing.T, label string, g *GrokRegexp, line string, expectLazyDFA bool) {
	t.Helper()

	for _, trimSpace := range []bool{true, false} {
		// 1. Oracle: Go stdlib regexp directly via Kill-Switch disabled
		SetDFAEngineEnabled(false)
		wantStr, wantStrErr := g.Run(line, trimSpace)
		wantAny, wantAnyErr := g.RunWithTypeInfo(line, trimSpace)
		SetDFAEngineEnabled(true)

		// 2. Lazy DFA: RunWithMeta
		var metaStr RunMeta
		gotStr, gotStrErr := g.RunWithMeta(line, trimSpace, &metaStr)
		if (wantStrErr == nil) != (gotStrErr == nil) || (wantStrErr != nil && wantStrErr.Error() != gotStrErr.Error()) {
			t.Fatalf("%s trim=%v Run err mismatch: want=%v got=%v", label, trimSpace, wantStrErr, gotStrErr)
		}
		if expectLazyDFA && metaStr.Path != RunPathLazyDFA {
			t.Fatalf("%s trim=%v expected RunPathLazyDFA, got %s/%s", label, trimSpace, metaStr.Path, metaStr.FallbackReason)
		}
		if wantStrErr == nil {
			if len(wantStr) != len(gotStr) {
				t.Fatalf("%s trim=%v Run len mismatch: want=%d got=%d", label, trimSpace, len(wantStr), len(gotStr))
			}
			for i := range wantStr {
				if wantStr[i] != gotStr[i] {
					t.Fatalf("%s trim=%v Run[%d] (%s) mismatch: want=%q got=%q", label, trimSpace, i, g.MatchName(i), wantStr[i], gotStr[i])
				}
			}
		}

		// 3. Lazy DFA: RunTo (reusable buffer)
		strBuf := make([]string, 0, g.MatchCount())
		gotTo, gotToErr := g.RunTo(line, trimSpace, strBuf)
		if (wantStrErr == nil) != (gotToErr == nil) {
			t.Fatalf("%s trim=%v RunTo err mismatch: want=%v got=%v", label, trimSpace, wantStrErr, gotToErr)
		}
		if wantStrErr == nil {
			for i := range wantStr {
				if wantStr[i] != gotTo[i] {
					t.Fatalf("%s trim=%v RunTo[%d] mismatch: want=%q got=%q", label, trimSpace, i, wantStr[i], gotTo[i])
				}
			}
		}

		// 4. Lazy DFA: RunWithTypeInfoWithMeta + RunWithTypeInfoTo
		var metaAny RunMeta
		gotAny, gotAnyErr := g.RunWithTypeInfoWithMeta(line, trimSpace, &metaAny)
		if (wantAnyErr == nil) != (gotAnyErr == nil) {
			t.Fatalf("%s trim=%v RunWithTypeInfo err mismatch: want=%v got=%v", label, trimSpace, wantAnyErr, gotAnyErr)
		}
		if expectLazyDFA && metaAny.Path != RunPathLazyDFA {
			t.Fatalf("%s trim=%v expected RunPathLazyDFA on typed run, got %s/%s", label, trimSpace, metaAny.Path, metaAny.FallbackReason)
		}
		anyBuf := make([]any, 0, g.MatchCount())
		gotAnyTo, gotAnyToErr := g.RunWithTypeInfoTo(line, trimSpace, anyBuf)
		if (wantAnyErr == nil) != (gotAnyToErr == nil) {
			t.Fatalf("%s trim=%v RunWithTypeInfoTo err mismatch: want=%v got=%v", label, trimSpace, wantAnyErr, gotAnyToErr)
		}
		if wantAnyErr == nil {
			for i := range wantAny {
				if !equalTypedVal(wantAny[i], gotAny[i]) {
					t.Fatalf("%s trim=%v RunWithTypeInfo[%d] (%s) mismatch: want=%#v got=%#v", label, trimSpace, i, g.MatchName(i), wantAny[i], gotAny[i])
				}
				if !equalTypedVal(wantAny[i], gotAnyTo[i]) {
					t.Fatalf("%s trim=%v RunWithTypeInfoTo[%d] (%s) mismatch: want=%#v got=%#v", label, trimSpace, i, g.MatchName(i), wantAny[i], gotAnyTo[i])
				}
			}
		}

		// 5. Lazy DFA: RunEachWithMeta (zero-boxing streaming callback)
		var metaEach RunMeta
		var eachRaw []string
		var eachCast []any
		eachErr := g.RunEachWithMeta(line, trimSpace, &metaEach, func(idx int, name string, raw string, kind ValueKind) bool {
			if idx != len(eachRaw) || name != g.MatchName(idx) || kind != g.MatchKind(idx) {
				t.Fatalf("%s trim=%v RunEach slot metadata mismatch at idx=%d name=%q kind=%v", label, trimSpace, idx, name, kind)
			}
			eachRaw = append(eachRaw, raw)
			switch kind {
			case ValueKindInt:
				eachCast = append(eachCast, ParseInt(raw))
			case ValueKindFloat:
				eachCast = append(eachCast, ParseFloat(raw))
			case ValueKindBool:
				eachCast = append(eachCast, ParseBool(raw))
			default:
				eachCast = append(eachCast, raw)
			}
			return true
		})
		if (wantStrErr == nil) != (eachErr == nil) {
			t.Fatalf("%s trim=%v RunEach err mismatch: want=%v got=%v", label, trimSpace, wantStrErr, eachErr)
		}
		if expectLazyDFA && metaEach.Path != RunPathLazyDFA {
			t.Fatalf("%s trim=%v expected RunPathLazyDFA on RunEach, got %s/%s", label, trimSpace, metaEach.Path, metaEach.FallbackReason)
		}
		if wantStrErr == nil {
			for i := range wantStr {
				if wantStr[i] != eachRaw[i] {
					t.Fatalf("%s trim=%v RunEach raw[%d] mismatch: want=%q got=%q", label, trimSpace, i, wantStr[i], eachRaw[i])
				}
				if !equalTypedVal(wantAny[i], eachCast[i]) {
					t.Fatalf("%s trim=%v RunEach cast[%d] mismatch: want=%#v got=%#v", label, trimSpace, i, wantAny[i], eachCast[i])
				}
			}
		}
	}
}

func equalTypedVal(a, b any) bool {
	if fa, ok := a.(float64); ok {
		fb, ok2 := b.(float64)
		if !ok2 {
			return false
		}
		if math.IsNaN(fa) && math.IsNaN(fb) {
			return true
		}
		return fa == fb
	}
	return a == b
}

// TestProductionLogsRealWorldEval validates 29 real-world system, cloud-native,
// application, database, and security log patterns (including typed captures,
// multiline stacktraces, IPv6, CJK/Unicode, and full cross-mismatch matrix).
func TestProductionLogsRealWorldEval(t *testing.T) {
	cases := loadProductionEvalCases()
	matchers := make([]*GrokRegexp, len(cases))
	allLines := make([]string, 0, len(cases)*2)

	for i, tc := range cases {
		g := compileProdEvalFixture(t, tc)
		matchers[i] = g

		t.Run(tc.category+"/"+tc.name, func(t *testing.T) {
			for li, line := range tc.lines {
				allLines = append(allLines, line)
				verifyAllAPIsParity(t, fmt.Sprintf("%s[%d]", tc.name, li), g, line, true)

				// Must match positive samples.
				vals, err := g.RunWithTypeInfo(line, true)
				if err != nil {
					t.Fatalf("expected match on sample %d, got err=%v", li, err)
				}
				if li == 0 {
					for k, want := range tc.wantTyped {
						got, ok := g.GetValAnyByName(k, vals)
						if !ok {
							t.Fatalf("missing expected typed field %q", k)
						}
						if !equalTypedVal(want, got) {
							t.Fatalf("field %q: want=%#v (%T), got=%#v (%T)", k, want, want, got, got)
						}
					}
					// Verify GetValCastByName parity with RunWithTypeInfo.
					rawVals, err := g.Run(line, true)
					if err != nil {
						t.Fatal(err)
					}
					for k, want := range tc.wantTyped {
						gotCast, ok := g.GetValCastByName(k, rawVals)
						if !ok || !equalTypedVal(want, gotCast) {
							t.Fatalf("GetValCastByName(%q): ok=%v want=%#v got=%#v", k, ok, want, gotCast)
						}
					}
				}
			}

			for ni, neg := range tc.negatives {
				verifyAllAPIsParity(t, fmt.Sprintf("%s/neg[%d]", tc.name, ni), g, neg, true)
				if _, err := g.Run(neg, true); err != ErrMismatch {
					t.Fatalf("expected ErrMismatch on negative[%d], got %v", ni, err)
				}
			}
		})
	}

	// Cross-mismatch matrix: every matcher against EVERY real log line across all categories!
	t.Run("cross_category_mismatch_matrix", func(t *testing.T) {
		checks := 0
		for i, tc := range cases {
			g := matchers[i]
			for j, line := range allLines {
				verifyAllAPIsParity(t, fmt.Sprintf("matrix/%s_vs_line%d", tc.name, j), g, line, true)
				checks++
			}
		}
		t.Logf("Verified %d cross-category (matcher x real_log) x 6 APIs x 2 trimSpace = %d parity checks with 0 diffs",
			checks, checks*12)
	})

	// Dirty production inputs: CRLF, NUL bytes, truncated lines, invalid UTF-8, 32 KiB stacktrace.
	t.Run("dirty_production_inputs_parity", func(t *testing.T) {
		stackFrame := "\n\tat com.guance.checkout.OrderService.process(OrderService.java:248)"
		stack32K := "java.lang.RuntimeException: downstream timeout" + strings.Repeat(stackFrame, (32*1024)/len(stackFrame)+1)

		for i, tc := range cases {
			g := matchers[i]
			base := tc.lines[0]
			dirtyInputs := []string{
				"",
				base + "\r\n",
				strings.ReplaceAll(base, "\n", "\r\n"),
				base[:len(base)/2],
				base + "\x00trailing",
				"\x00" + base,
				base + "\xff\xfe",
				"\xc3" + base,
				base[:len(base)/3] + "\xed\xa0\x80" + base[len(base)/3:],
				stack32K,
				stack32K + "\n" + base,
			}
			for di, in := range dirtyInputs {
				// Invalid UTF-8 inputs may legitimately take FallbackInvalidUTF8, so expectLazyDFA=false.
				verifyAllAPIsParity(t, fmt.Sprintf("dirty/%s[%d]", tc.name, di), g, in, false)
			}
		}
	})

	// MatcherSet multi-rule routing across all 29 real-world matchers + concurrent -race check.
	t.Run("matcher_set_and_concurrent_parity", func(t *testing.T) {
		setPatterns := make([]MatcherSetPattern, len(cases))
		for i, tc := range cases {
			setPatterns[i] = MatcherSetPattern{ID: tc.category + "/" + tc.name, Matcher: matchers[i]}
		}
		ms, err := NewMatcherSet(setPatterns)
		if err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		for gIdx := 0; gIdx < 8; gIdx++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				buf := make([]string, 0, ms.MatchCount())
				for i, tc := range cases {
					id, ret, err := ms.RunFirstTo(tc.lines[0], true, buf)
					if err != nil {
						t.Errorf("MatcherSet miss on %s: %v", tc.name, err)
						return
					}
					wantID := tc.category + "/" + tc.name
					if id != wantID {
						// Only acceptable if an earlier matcher also matches via stdlib regexp.
						idx := -1
						for k, p := range setPatterns {
							if p.ID == id {
								idx = k
								break
							}
						}
						if idx < 0 || idx > i || !matchers[idx].re.MatchString(tc.lines[0]) {
							t.Errorf("MatcherSet routed %s to unexpected %s", wantID, id)
							return
						}
					}
					if len(ret) == 0 {
						t.Errorf("MatcherSet empty captures for %s", id)
						return
					}
				}
			}()
		}
		wg.Wait()
	})
}

// TestTypedPatternsComprehensiveEdgeCases exercises every typed capture conversion
// (:int, :float, :bool, :string, :str), optional absent/present typed groups,
// nested alias varbType inheritance, overflow/NaN/Inf, trimSpace=true/false, and Unicode whitespace.
func TestTypedPatternsComprehensiveEdgeCases(t *testing.T) {
	store := PatternStorage{CopyDenormalizedDefalutPatterns()}

	t.Run("optional_typed_groups_present_partial_absent", func(t *testing.T) {
		pat := `^svc=%{WORD:svc:string}(?: status=%{INT:status:int})?(?: rate=%{NUMBER:rate:float})?(?: ok=%{WORD:ok:bool})?(?: tag=%{WORD:tag:str})?$`
		g, err := CompilePattern(pat, store)
		if err != nil {
			t.Fatal(err)
		}
		if !g.WithTypeInfo() {
			t.Fatal("expected WithTypeInfo() == true")
		}

		samples := []struct {
			line string
			want []any
		}{
			{
				line: "svc=pay status=200 rate=99.5 ok=true tag=canary",
				want: []any{"pay", int64(200), float64(99.5), true, "canary"},
			},
			{
				line: "svc=pay status=-42 ok=false",
				want: []any{"pay", int64(-42), float64(0), false, ""},
			},
			{
				line: "svc=pay rate=.25 tag=blue",
				want: []any{"pay", int64(0), float64(0.25), false, "blue"},
			},
			{
				line: "svc=pay",
				want: []any{"pay", int64(0), float64(0), false, ""},
			},
		}
		for i, s := range samples {
			verifyAllAPIsParity(t, fmt.Sprintf("opt_typed[%d]", i), g, s.line, true)
			got, err := g.RunWithTypeInfo(s.line, true)
			if err != nil {
				t.Fatalf("sample %d unexpected err: %v", i, err)
			}
			for j := range s.want {
				if !equalTypedVal(s.want[j], got[j]) {
					t.Fatalf("sample %d slot %d (%s): want=%#v got=%#v", i, j, g.MatchName(j), s.want[j], got[j])
				}
			}
		}
	})

	t.Run("numeric_bool_trim_and_overflow_edge_cases", func(t *testing.T) {
		pat := `^i=\[%{DATA:i:int}\] f=\[%{DATA:f:float}\] b=\[%{DATA:b:bool}\] s=\[%{DATA:s:string}\]$`
		g, err := CompilePattern(pat, store)
		if err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			line      string
			trimSpace bool
			wantI     int64
			wantF     float64
			wantB     bool
			wantS     string
		}{
			{`i=[ 42 ] f=[ -3.14e-2 ] b=[ TRUE ] s=[  hello 世界  ]`, true, 42, -0.0314, true, "hello 世界"},
			{`i=[ 42 ] f=[ -3.14e-2 ] b=[ TRUE ] s=[  hello 世界  ]`, false, 0, 0, false, "  hello 世界  "},
			{`i=[0x2a] f=[.5] b=[1] s=[` + "\u3000" + `全角空格` + "\u3000" + `]`, true, 42, 0.5, true, "全角空格"},
			{`i=[0755] f=[1E+6] b=[f] s=[emoji🚀]`, true, 0755, 1e6, false, "emoji🚀"},
			{`i=[-9223372036854775808] f=[+Inf] b=[T] s=[]`, true, math.MinInt64, math.Inf(1), true, ""},
			{`i=[9223372036854775807] f=[-Inf] b=[0] s=[ok]`, true, math.MaxInt64, math.Inf(-1), false, "ok"},
			{`i=[99999999999999999999999] f=[NaN] b=[yes] s=[overflow]`, true, math.MaxInt64, math.NaN(), false, "overflow"},
			{`i=[not_int] f=[not_float] b=[invalid] s=[bad]`, true, 0, 0, false, "bad"},
		}
		for idx, tc := range cases {
			verifyAllAPIsParity(t, fmt.Sprintf("edge_typed[%d]", idx), g, tc.line, true)
			vals, err := g.RunWithTypeInfo(tc.line, tc.trimSpace)
			if err != nil {
				t.Fatalf("case %d err: %v", idx, err)
			}
			if vals[0] != tc.wantI {
				t.Fatalf("case %d i: want=%d got=%#v", idx, tc.wantI, vals[0])
			}
			if !equalTypedVal(tc.wantF, vals[1]) {
				t.Fatalf("case %d f: want=%v got=%#v", idx, tc.wantF, vals[1])
			}
			if vals[2] != tc.wantB {
				t.Fatalf("case %d b: want=%v got=%#v", idx, tc.wantB, vals[2])
			}
			if vals[3] != tc.wantS {
				t.Fatalf("case %d s: want=%q got=%#v", idx, tc.wantS, vals[3])
			}
		}
	})

	t.Run("nested_custom_alias_typed_var_inheritance", func(t *testing.T) {
		pats := CopyDefalutPatterns()
		pats["INNER_METRICS"] = `code=%{INT:code:int} lat=%{NUMBER:lat:float} hit=%{WORD:hit:bool}`
		pats["OUTER_LOG"] = `^\[%{TIMESTAMP_ISO8601:ts}\] %{INNER_METRICS} bytes=%{INT:bytes:int}$`
		de, errs := DenormalizePatternsFromMap(pats)
		if len(errs) != 0 {
			t.Fatalf("denormalize errs: %v", errs)
		}
		g, err := CompilePattern(`%{OUTER_LOG}`, PatternStorage{de})
		if err != nil {
			t.Fatal(err)
		}
		line := `[2026-12-28T08:00:01Z] code=206 lat=4.25 hit=true bytes=8192`
		verifyAllAPIsParity(t, "nested_typed_alias", g, line, true)
		vals, err := g.RunWithTypeInfo(line, true)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]any{
			"code":  int64(206),
			"lat":   float64(4.25),
			"hit":   true,
			"bytes": int64(8192),
		}
		for k, w := range want {
			got, ok := g.GetValAnyByName(k, vals)
			if !ok || !equalTypedVal(w, got) {
				t.Fatalf("nested field %q: ok=%v want=%#v got=%#v", k, ok, w, got)
			}
		}
	})

	t.Run("duplicate_named_capture_alternation_and_httpd_errorlog", func(t *testing.T) {
		// 1. Built-in HTTPD_ERRORLOG alternates HTTPD20_ERRORLOG | HTTPD24_ERRORLOG
		// which share timestamp and loglevel names. Both branches must preserve values!
		httpd, err := CompilePattern(`%{HTTPD_ERRORLOG}`, store)
		if err != nil {
			t.Fatal(err)
		}
		apache20 := `[Wed Oct 11 14:32:52 2000] [error] [client 127.0.0.1] client denied by server configuration: /export/home/live/ap/htdocs/test`
		apache24 := `[Wed Jun 02 16:32:14.123456 2021] [authz_core:error] [pid 1234:tid 140735] [client 10.0.0.1:51234] AH01630: client denied`
		for _, tc := range []struct {
			name, line, wantTS, wantLvl string
		}{
			{"apache20", apache20, "Wed Oct 11 14:32:52 2000", "error"},
			{"apache24", apache24, "Wed Jun 02 16:32:14.123456 2021", "error"},
		} {
			verifyAllAPIsParity(t, "httpd/"+tc.name, httpd, tc.line, true)
			ret, err := httpd.Run(tc.line, true)
			if err != nil {
				t.Fatalf("%s err: %v", tc.name, err)
			}
			ts, ok1 := httpd.GetValByName("timestamp", ret)
			lvl, ok2 := httpd.GetValByName("loglevel", ret)
			if !ok1 || ts != tc.wantTS || !ok2 || lvl != tc.wantLvl {
				t.Fatalf("%s got timestamp=%q (%v), loglevel=%q (%v); want %q / %q",
					tc.name, ts, ok1, lvl, ok2, tc.wantTS, tc.wantLvl)
			}
		}

		// 2. Typed alternation duplicate capture names (both branch 1 and branch 2!)
		altTyped, err := CompilePattern(`^(?:a=%{INT:val:int}|b=%{INT:val:int})$`, store)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			line string
			want int64
		}{
			{"a=11", 11},
			{"b=22", 22},
		} {
			verifyAllAPIsParity(t, "alt_typed/"+tc.line, altTyped, tc.line, true)
			vals, err := altTyped.RunWithTypeInfo(tc.line, true)
			if err != nil {
				t.Fatalf("%s err: %v", tc.line, err)
			}
			got, ok := altTyped.GetValAnyByName("val", vals)
			if !ok || got != tc.want {
				t.Fatalf("%s val: ok=%v want=%d got=%#v", tc.line, ok, tc.want, got)
			}
		}

		// 3. Sequential duplicate capture names: rightmost matched still wins.
		seqDup, err := CompilePattern(`^(?P<x>\w+) (?P<y>\d+) (?P<x>\w+)$`, store)
		if err != nil {
			t.Fatal(err)
		}
		verifyAllAPIsParity(t, "seq_dup", seqDup, "first 99 second", true)
		ret, err := seqDup.Run("first 99 second", true)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := seqDup.GetValByName("x", ret); !ok || got != "second" {
			t.Fatalf("seq_dup x: ok=%v got=%q want=%q", ok, got, "second")
		}
	})
}

// BenchmarkCompareProductionLogs benchmarks all 29 real-world system, cloud-native,
// application, database, and security typed patterns (Lazy DFA vs Go stdlib regexp)
// using both RunWithTypeInfo and zero-boxing RunEach.
func BenchmarkCompareProductionLogs(b *testing.B) {
	for _, tc := range loadProductionEvalCases() {
		tc := tc
		g := compileProdEvalFixture(b, tc)
		line := tc.lines[0]
		name := tc.category + "/" + tc.name

		runBenchBothEngines(b, name+"/Typed", func(b *testing.B) {
			buf := make([]any, 0, g.MatchCount())
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ret, err := g.RunWithTypeInfoTo(line, true, buf)
				if err != nil || len(ret) == 0 {
					b.Fatal(err)
				}
			}
		})

		runBenchBothEngines(b, name+"/RunEach", func(b *testing.B) {
			var sinkI int64
			var sinkF float64
			var sinkB bool
			var sinkN int
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				err := g.RunEach(line, true, func(_ int, _ string, raw string, kind ValueKind) bool {
					switch kind {
					case ValueKindInt:
						sinkI += ParseInt(raw)
					case ValueKindFloat:
						sinkF += ParseFloat(raw)
					case ValueKindBool:
						sinkB = ParseBool(raw)
					default:
						sinkN += len(raw)
					}
					return true
				})
				if err != nil {
					b.Fatal(err)
				}
			}
			_, _, _, _ = sinkI, sinkF, sinkB, sinkN
		})
	}
}
