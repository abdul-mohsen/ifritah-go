package scripts_test

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type probeReport struct {
	OK      bool `json:"ok"`
	Summary struct {
		PASS int `json:"PASS"`
		WARN int `json:"WARN"`
		FAIL int `json:"FAIL"`
		INFO int `json:"INFO"`
	} `json:"summary"`
	Checks []struct {
		Status string `json:"status"`
		Check  string `json:"check"`
		Detail string `json:"detail"`
		Hint   string `json:"hint"`
	} `json:"checks"`
	Hints []string `json:"hints"`
}

func (r probeReport) findCheck(name string) (status, detail string, found bool) {
	for _, c := range r.Checks {
		if c.Check == name {
			return c.Status, c.Detail, true
		}
	}
	return "", "", false
}

func resolveBashAndPython(t *testing.T) (bashBin, pythonBin string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		for _, candidate := range []string{
			`C:\Program Files\Git\bin\bash.exe`,
			`C:\Program Files\Git\usr\bin\bash.exe`,
		} {
			if _, err := os.Stat(candidate); err == nil {
				bashBin = candidate
				break
			}
		}
	}
	if bashBin == "" {
		var err error
		bashBin, err = exec.LookPath("bash")
		if err != nil {
			t.Skip("bash not available")
		}
	}

	for _, pyName := range []string{"python3", "python"} {
		p, err := exec.LookPath(pyName)
		if err != nil {
			continue
		}
		out, err := exec.Command(p, "-c", "import sys; print(sys.executable)").Output()
		if err == nil {
			resolved := strings.TrimSpace(string(out))
			if resolved != "" {
				pythonBin = resolved
				break
			}
		}
	}
	if pythonBin == "" {
		t.Skip("python3 not available")
	}
	return bashBin, pythonBin
}

func runAvailabilityScript(t *testing.T, extraEnv []string, args ...string) (int, string, string) {
	t.Helper()
	bashBin, pythonBin := resolveBashAndPython(t)
	scriptPath, err := filepath.Abs("test-zatca-onboard-availability.sh")
	if err != nil {
		t.Fatalf("abs script path: %v", err)
	}
	if runtime.GOOS == "windows" {
		scriptPath = filepath.ToSlash(scriptPath)
	}
	cmdArgs := append([]string{scriptPath}, args...)
	cmd := exec.Command(bashBin, cmdArgs...)
	env := append([]string{}, os.Environ()...)
	env = append(env, "PYTHON_BIN="+pythonBin)
	env = append(env, extraEnv...)
	cmd.Env = env

	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			t.Fatalf("exec availability script failed: %v (stderr=%s)", err, stderr.String())
		}
	}
	return exitCode, stdout.String(), stderr.String()
}

func parseReport(t *testing.T, stdout, stderr string) probeReport {
	t.Helper()
	var rep probeReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	return rep
}

type fakeNATSMode int

const (
	natsModeHealthyResponder fakeNATSMode = iota
	natsModeNoResponders
	natsModeAuthFail
	natsModePermDenied
	natsModeTimeout
	natsModeUnexpectedAccept
)

type probeFakeNATS struct {
	ln           net.Listener
	addr         string
	mode         fakeNATSMode
	expectedUser string
	expectedPass string

	mu             sync.Mutex
	conns          map[net.Conn]struct{}
	receivedSubjs  []string
	receivedBodies [][]byte
	wg             sync.WaitGroup
}

func startProbeFakeNATS(t *testing.T, mode fakeNATSMode, user, pass string) *probeFakeNATS {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake NATS: %v", err)
	}
	s := &probeFakeNATS{
		ln:           ln,
		addr:         ln.Addr().String(),
		mode:         mode,
		expectedUser: user,
		expectedPass: pass,
		conns:        make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(s.Close)
	return s
}

func (s *probeFakeNATS) Close() {
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *probeFakeNATS) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go s.serveConn(conn)
	}
}

func (s *probeFakeNATS) serveConn(conn net.Conn) {
	defer s.wg.Done()
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()

	authReq := s.expectedUser != "" || s.expectedPass != "" || s.mode == natsModeAuthFail
	info := fmt.Sprintf("INFO {\"server_id\":\"TEST\",\"version\":\"2.10.0\",\"proto\":1,\"max_payload\":1048576,\"headers\":true,\"auth_required\":%t}\r\n", authReq)
	if _, err := io.WriteString(conn, info); err != nil {
		return
	}

	r := bufio.NewReader(conn)
	inboxSID := "1"
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "CONNECT "):
			var cfg struct {
				User string `json:"user"`
				Pass string `json:"pass"`
			}
			_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "CONNECT ")), &cfg)
			if s.mode == natsModeAuthFail || (s.expectedUser != "" && (cfg.User != s.expectedUser || cfg.Pass != s.expectedPass)) {
				_, _ = io.WriteString(conn, "-ERR 'Authorization Violation'\r\n")
				return
			}
		case line == "PING":
			_, _ = io.WriteString(conn, "PONG\r\n")
		case strings.HasPrefix(line, "SUB "):
			fields := strings.Fields(line)
			if len(fields) >= 3 {
				inboxSID = fields[len(fields)-1]
			}
		case strings.HasPrefix(line, "PUB "):
			fields := strings.Fields(line)
			if len(fields) < 3 {
				return
			}
			subj := fields[1]
			reply := ""
			sizeIdx := 2
			if len(fields) == 4 {
				reply = fields[2]
				sizeIdx = 3
			}
			n, err := strconv.Atoi(fields[sizeIdx])
			if err != nil {
				return
			}
			buf := make([]byte, n+2)
			if _, err := io.ReadFull(r, buf); err != nil {
				return
			}
			payload := append([]byte(nil), buf[:n]...)
			s.mu.Lock()
			s.receivedSubjs = append(s.receivedSubjs, subj)
			s.receivedBodies = append(s.receivedBodies, payload)
			s.mu.Unlock()

			switch s.mode {
			case natsModePermDenied:
				_, _ = io.WriteString(conn, fmt.Sprintf("-ERR 'Permissions Violation for Publish to %q'\r\n", subj))
				return
			case natsModeNoResponders:
				hdr := "NATS/1.0 503\r\n\r\n"
				msg := fmt.Sprintf("HMSG %s %s %d %d\r\n%s\r\n", reply, inboxSID, len(hdr), len(hdr), hdr)
				_, _ = io.WriteString(conn, msg)
			case natsModeTimeout:
				// Intentionally do not reply so probe hits RESPONDER_TIMEOUT.
			case natsModeUnexpectedAccept:
				body := `{"accepted":true}`
				msg := fmt.Sprintf("MSG %s %s %d\r\n%s\r\n", reply, inboxSID, len(body), body)
				_, _ = io.WriteString(conn, msg)
			case natsModeHealthyResponder:
				body := `{"accepted":false,"error":"tenant_key is required and must be at most 64 characters"}`
				msg := fmt.Sprintf("MSG %s %s %d\r\n%s\r\n", reply, inboxSID, len(body), body)
				_, _ = io.WriteString(conn, msg)
			}
		}
	}
}

func TestAvailabilityScriptNATSOutcomes(t *testing.T) {
	const secretPass = "SuperSecretNatsPass98765"

	t.Run("healthy_responder", func(t *testing.T) {
		srv := startProbeFakeNATS(t, natsModeHealthyResponder, "zatca_daemon", secretPass)
		code, stdout, stderr := runAvailabilityScript(
			t,
			[]string{"NATS_USER=zatca_daemon", "NATS_PASSWORD=" + secretPass},
			"--nats-url", "nats://"+srv.addr,
			"--db-name", "tenant_acme",
			"--timeout", "3",
			"--json",
		)
		if code != 0 {
			t.Fatalf("exit code = %d; want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if strings.Contains(stdout+stderr, secretPass) {
			t.Fatalf("NATS_PASSWORD leaked in output")
		}
		rep := parseReport(t, stdout, stderr)
		if !rep.OK {
			t.Fatalf("report.OK = false; want true: %+v", rep)
		}
		status, _, ok := rep.findCheck("nats.onboard_probe.responder_available")
		if !ok || status != "PASS" {
			t.Fatalf("expected PASS nats.onboard_probe.responder_available, got %+v", rep.Checks)
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if len(srv.receivedSubjs) != 1 || srv.receivedSubjs[0] != "control.zatca.onboard.tenant_acme.0" {
			t.Fatalf("probed subjects = %v; want [control.zatca.onboard.tenant_acme.0]", srv.receivedSubjs)
		}
		var probeReq map[string]any
		if err := json.Unmarshal(srv.receivedBodies[0], &probeReq); err != nil {
			t.Fatalf("decode probe body: %v", err)
		}
		if probeReq["branch_id"] != float64(0) || probeReq["otp"] != "" {
			t.Fatalf("probe body must be side-effect-free (branch_id=0, otp=''), got %v", probeReq)
		}
	})

	cases := []struct {
		name      string
		mode      fakeNATSMode
		wantCheck string
	}{
		{"no_responders", natsModeNoResponders, "nats.onboard_probe.no_responder"},
		{"auth_failed", natsModeAuthFail, "nats.onboard_probe.nats_auth_failed"},
		{"permission_denied", natsModePermDenied, "nats.onboard_probe.nats_permission_denied"},
		{"responder_timeout", natsModeTimeout, "nats.onboard_probe.responder_timeout"},
		{"unexpected_accept", natsModeUnexpectedAccept, "nats.onboard_probe.unexpected_probe_accept"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := startProbeFakeNATS(t, tc.mode, "zatca_daemon", secretPass)
			code, stdout, stderr := runAvailabilityScript(
				t,
				[]string{"NATS_USER=zatca_daemon", "NATS_PASSWORD=" + secretPass},
				"--nats-url", "nats://"+srv.addr,
				"--db-name", "tenant_acme",
				"--timeout", "0.6",
				"--json",
			)
			if code != 1 {
				t.Fatalf("exit code = %d; want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			if strings.Contains(stdout+stderr, secretPass) {
				t.Fatalf("NATS_PASSWORD leaked in output")
			}
			rep := parseReport(t, stdout, stderr)
			status, _, ok := rep.findCheck(tc.wantCheck)
			if !ok || status != "FAIL" {
				t.Fatalf("expected FAIL %s, got %+v", tc.wantCheck, rep.Checks)
			}
		})
	}

	t.Run("nats_unreachable", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		deadAddr := ln.Addr().String()
		_ = ln.Close()

		code, stdout, stderr := runAvailabilityScript(
			t,
			nil,
			"--nats-url", "nats://"+deadAddr,
			"--db-name", "tenant_acme",
			"--timeout", "1",
			"--json",
		)
		if code != 1 {
			t.Fatalf("exit code = %d; want 1\nstdout:\n%s", code, stdout)
		}
		rep := parseReport(t, stdout, stderr)
		status, _, ok := rep.findCheck("nats.onboard_probe.nats_unreachable")
		if !ok || status != "FAIL" {
			t.Fatalf("expected FAIL nats.onboard_probe.nats_unreachable, got %+v", rep.Checks)
		}
	})
}

func TestAvailabilityScriptDaemonHealthzAndBackendHTTP(t *testing.T) {
	const (
		monitorPass = "MonitorSecretPass777"
		adminJWT    = "eyJhbGciOiJIUzI1NiJ9.SuperSecretAdminToken.Signature"
		liveOTP     = "654321"
	)

	var (
		daemonStatus int
		daemonBody   string
		onboardCode  int
		onboardBody  string
	)

	daemonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("health:"+monitorPass))
		if r.Header.Get("Authorization") != wantAuth {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(daemonStatus)
		_, _ = io.WriteString(w, daemonBody)
	}))
	defer daemonSrv.Close()

	backendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			_, _ = io.WriteString(w, `{"status":"ok"}`)
		case "/version":
			_, _ = io.WriteString(w, `{"version":"v1.2.3","commit_short":"82f7dde","channel":"dev"}`)
		case "/api/v2/branch/7/zatca":
			if r.Header.Get("Authorization") != "Bearer "+adminJWT {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case "/api/v2/branch/7/zatca/onboard":
			if r.Header.Get("Authorization") != "Bearer "+adminJWT {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var req struct {
				OTP string `json:"otp"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.OTP == "probe" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"detail":"OTP must be 6 numbers"}`)
				return
			}
			w.WriteHeader(onboardCode)
			_, _ = io.WriteString(w, onboardBody)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer backendSrv.Close()

	natsSrv := startProbeFakeNATS(t, natsModeHealthyResponder, "", "")

	t.Run("all_healthy_non_destructive", func(t *testing.T) {
		daemonStatus = http.StatusOK
		daemonBody = `{"status":"healthy","ready":true,"active_workers":1,"tenants":[{"tenant":"acme","database":"tenant_acme","status":"ready","ready":true,"branch_discovery":"ok","expected_branches":1,"active_workers":1}]}`

		code, stdout, stderr := runAvailabilityScript(
			t,
			[]string{"ZATCA_MONITOR_PASSWORD=" + monitorPass, "AUTH_TOKEN=" + adminJWT},
			"--nats-url", "nats://"+natsSrv.addr,
			"--db-name", "tenant_acme",
			"--daemon-health-url", daemonSrv.URL+"/healthz",
			"--backend-url", backendSrv.URL,
			"--branch-id", "7",
			"--json",
		)
		if code != 0 {
			t.Fatalf("exit code = %d; want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		for _, sec := range []string{monitorPass, adminJWT} {
			if strings.Contains(stdout+stderr, sec) {
				t.Fatalf("secret %q leaked in output", sec)
			}
		}
		rep := parseReport(t, stdout, stderr)
		for _, want := range []string{
			"nats.onboard_probe.responder_available",
			"daemon.healthz",
			"daemon.tenant",
			"backend.http.healthz",
			"backend.http.onboard_route",
		} {
			st, _, ok := rep.findCheck(want)
			if !ok || st != "PASS" {
				t.Fatalf("expected PASS %s, got %+v", want, rep.Checks)
			}
		}
	})

	t.Run("daemon_missing_tenant_and_live_500", func(t *testing.T) {
		daemonStatus = http.StatusOK
		daemonBody = `{"status":"healthy","ready":true,"active_workers":1,"tenants":[{"tenant":"other","database":"tenant_other","status":"ready","ready":true}]}`
		onboardCode = http.StatusInternalServerError
		onboardBody = ""

		code, stdout, stderr := runAvailabilityScript(
			t,
			[]string{"ZATCA_MONITOR_PASSWORD=" + monitorPass, "AUTH_TOKEN=" + adminJWT},
			"--db-name", "tenant_acme",
			"--daemon-health-url", daemonSrv.URL+"/healthz",
			"--backend-url", backendSrv.URL,
			"--branch-id", "7",
			"--test-otp", liveOTP,
			"--json",
		)
		if code != 1 {
			t.Fatalf("exit code = %d; want 1\nstdout:\n%s", code, stdout)
		}
		if strings.Contains(stdout+stderr, liveOTP) || strings.Contains(stdout+stderr, adminJWT) {
			t.Fatalf("OTP or JWT leaked in output")
		}
		rep := parseReport(t, stdout, stderr)
		if st, _, ok := rep.findCheck("daemon.tenant"); !ok || st != "FAIL" {
			t.Fatalf("expected FAIL daemon.tenant, got %+v", rep.Checks)
		}
		if st, _, ok := rep.findCheck("backend.http.onboard_live"); !ok || st != "FAIL" {
			t.Fatalf("expected FAIL backend.http.onboard_live, got %+v", rep.Checks)
		}
	})

	t.Run("live_503_and_200", func(t *testing.T) {
		onboardCode = http.StatusServiceUnavailable
		onboardBody = `{"detail":"ZATCA daemon has no onboarding responder on the configured NATS server"}`
		code, stdout, stderr := runAvailabilityScript(
			t,
			[]string{"AUTH_TOKEN=" + adminJWT},
			"--backend-url", backendSrv.URL,
			"--branch-id", "7",
			"--test-otp", liveOTP,
			"--json",
		)
		if code != 1 {
			t.Fatalf("503 exit code = %d; want 1", code)
		}
		rep := parseReport(t, stdout, stderr)
		if st, _, ok := rep.findCheck("backend.http.onboard_live"); !ok || st != "FAIL" {
			t.Fatalf("expected FAIL backend.http.onboard_live on 503, got %+v", rep.Checks)
		}

		onboardCode = http.StatusOK
		onboardBody = `{}`
		code, stdout, stderr = runAvailabilityScript(
			t,
			[]string{"AUTH_TOKEN=" + adminJWT},
			"--backend-url", backendSrv.URL,
			"--branch-id", "7",
			"--test-otp", liveOTP,
			"--json",
		)
		if code != 0 {
			t.Fatalf("200 exit code = %d; want 0\nstdout:\n%s", code, stdout)
		}
		rep = parseReport(t, stdout, stderr)
		if st, _, ok := rep.findCheck("backend.http.onboard_live"); !ok || st != "PASS" {
			t.Fatalf("expected PASS backend.http.onboard_live on 200, got %+v", rep.Checks)
		}
	})

	t.Run("test_otp_requires_backend_url_and_token", func(t *testing.T) {
		code, _, _ := runAvailabilityScript(
			t,
			nil,
			"--nats-url", "nats://"+natsSrv.addr,
			"--db-name", "tenant_acme",
			"--test-otp", liveOTP,
		)
		if code != 2 {
			t.Fatalf("exit code = %d; want 2 when --test-otp lacks --backend-url/AUTH_TOKEN", code)
		}
	})
}

func writeMockCLI(t *testing.T, dir, name, pyBody string) string {
	t.Helper()
	_, pythonBin := resolveBashAndPython(t)
	pyPath := filepath.Join(dir, name+".py")
	if err := os.WriteFile(pyPath, []byte(pyBody), 0o600); err != nil {
		t.Fatalf("write mock py: %v", err)
	}
	if runtime.GOOS == "windows" {
		cmdPath := filepath.Join(dir, name+".cmd")
		content := fmt.Sprintf("@\"%s\" \"%s\" %%*\r\n", pythonBin, pyPath)
		if err := os.WriteFile(cmdPath, []byte(content), 0o700); err != nil {
			t.Fatalf("write mock cmd: %v", err)
		}
		return cmdPath
	}
	shPath := filepath.Join(dir, name)
	content := fmt.Sprintf("#!/usr/bin/env sh\nexec \"%s\" \"%s\" \"$@\"\n", pythonBin, pyPath)
	if err := os.WriteFile(shPath, []byte(content), 0o700); err != nil {
		t.Fatalf("write mock sh: %v", err)
	}
	return shPath
}

func TestAvailabilityScriptDokkuModeParityAndRedaction(t *testing.T) {
	const (
		cfgNatsPass  = "ConfigNatsPassword9999"
		appWrongPass = "WrongDokkuPassword1111"
		monPass      = "ConfigMonitorPass4444"
		leakedJWT    = "BearerSecretTokenInLogs12345"
	)

	natsSrv := startProbeFakeNATS(t, natsModeHealthyResponder, "zatca_daemon", cfgNatsPass)
	_, natsPort, err := net.SplitHostPort(natsSrv.addr)
	if err != nil {
		t.Fatal(err)
	}

	daemonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("health:"+monPass))
		if r.Header.Get("Authorization") != wantAuth {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"healthy","ready":true,"active_workers":1,"tenants":[{"tenant":"dev","database":"tenant_dev","status":"ready","ready":true,"branch_discovery":"ok","expected_branches":1,"active_workers":1}]}`)
	}))
	defer daemonSrv.Close()
	monHost, monPort, err := net.SplitHostPort(strings.TrimPrefix(daemonSrv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.env")
	cfgContent := fmt.Sprintf(
		"ZATCA_DAEMON_ENABLED=1\r\n"+
			"ZATCA_NATS_PORT=%s\r\n"+
			"ZATCA_NATS_MONITOR_HOST=%s\r\n"+
			"ZATCA_NATS_MONITOR_PORT=%s\r\n"+
			"ZATCA_MONITOR_PASSWORD=%s\r\n"+
			"NATS_USER=zatca_daemon\r\n"+
			"NATS_PASSWORD=%s\r\n",
		natsPort, monHost, monPort, monPass, cfgNatsPass,
	)
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	dokkuMock := writeMockCLI(t, tmpDir, "mock-dokku", `
import os, sys
args = sys.argv[1:]
if args[:2] == ["apps:exists", "dev-backend"]:
    sys.exit(0)
if args[:2] == ["config:get", "dev-backend"] and len(args) == 3:
    key = args[2]
    vals = {
        "DBNAME": "tenant_dev",
        "NATS_URL": os.environ["MOCK_NATS_URL"],
        "NATS_USER": os.environ.get("MOCK_NATS_USER", "zatca_daemon"),
        "NATS_PASSWORD": os.environ.get("MOCK_NATS_PASSWORD", ""),
        "SERVER_PORT": "8090",
        "BASEURL": "/api/v2",
    }
    print(vals.get(key, ""))
    sys.exit(0)
if args[:2] == ["docker-options:report", "dev-backend"]:
    print(os.environ.get("MOCK_DOCKER_OPTS", ""))
    sys.exit(0)
sys.exit(1)
`)

	dockerMock := writeMockCLI(t, tmpDir, "mock-docker", `
import os, sys
args = sys.argv[1:]
if args[:1] == ["ps"]:
    print("abcdef1234567890")
    sys.exit(0)
if args[:2] == ["exec", "abcdef1234567890"]:
    joined = " ".join(args[2:])
    if "/healthz" in joined:
        print('{"status":"ok"}')
        sys.exit(0)
    if "/version" in joined:
        print('{"version":"v1.2.3","commit_short":"82f7dde","channel":"dev","built_at":"2026-12-02T20:00:00Z"}')
        sys.exit(0)
    if "nc -z" in joined:
        sys.exit(int(os.environ.get("MOCK_NC_EXIT", "0")))
if args[:1] == ["logs"]:
    print(os.environ.get("MOCK_LOGS", ""))
    sys.exit(0)
sys.exit(1)
`)

	t.Run("healthy_dokku_tenant_with_log_redaction", func(t *testing.T) {
		code, stdout, stderr := runAvailabilityScript(
			t,
			[]string{
				"DOKKU_BIN=" + dokkuMock,
				"DOCKER_BIN=" + dockerMock,
				"MOCK_NATS_URL=nats://127.0.0.1:" + natsPort,
				"MOCK_NATS_USER=zatca_daemon",
				"MOCK_NATS_PASSWORD=" + cfgNatsPass,
				"MOCK_DOCKER_OPTS=--add-host=host.docker.internal:host-gateway",
				"MOCK_NC_EXIT=0",
				"MOCK_LOGS=[zatca-publisher] NATS connected to nats://127.0.0.1:" + natsPort + " Bearer " + leakedJWT,
			},
			"--tenant", "dev",
			"--config", cfgPath,
			"--json",
		)
		if code != 0 {
			t.Fatalf("exit code = %d; want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		for _, sec := range []string{cfgNatsPass, monPass, leakedJWT} {
			if strings.Contains(stdout+stderr, sec) {
				t.Fatalf("secret %q leaked in output", sec)
			}
		}
		rep := parseReport(t, stdout, stderr)
		for _, want := range []string{
			"dokku.app",
			"dokku.config.parity",
			"container.healthz",
			"container.nats_tcp",
			"nats.onboard_probe.responder_available",
			"daemon.healthz",
			"daemon.tenant",
		} {
			st, _, ok := rep.findCheck(want)
			if !ok || st != "PASS" {
				t.Fatalf("expected PASS %s, got %+v", want, rep.Checks)
			}
		}
	})

	t.Run("broken_dokku_app_not_masked_by_config_env", func(t *testing.T) {
		code, stdout, stderr := runAvailabilityScript(
			t,
			[]string{
				"DOKKU_BIN=" + dokkuMock,
				"DOCKER_BIN=" + dockerMock,
				"MOCK_NATS_URL=nats://host.docker.internal:" + natsPort,
				"MOCK_NATS_USER=zatca_daemon",
				"MOCK_NATS_PASSWORD=" + appWrongPass,
				"MOCK_DOCKER_OPTS=",
				"MOCK_NC_EXIT=1",
				`MOCK_LOGS=ZATCA onboarding NATS authentication failed: Authorization Violation {"otp":"999888"} ` + appWrongPass,
			},
			"--tenant", "dev",
			"--config", cfgPath,
			"--nats-host", "127.0.0.1",
			"--json",
		)
		if code != 1 {
			t.Fatalf("exit code = %d; want 1\nstdout:\n%s", code, stdout)
		}
		for _, sec := range []string{cfgNatsPass, appWrongPass, monPass, "999888"} {
			if strings.Contains(stdout+stderr, sec) {
				t.Fatalf("secret %q leaked in output", sec)
			}
		}
		rep := parseReport(t, stdout, stderr)
		for _, wantFail := range []string{
			"dokku.config.parity",
			"dokku.host_gateway",
			"container.nats_tcp",
			"nats.onboard_probe.nats_auth_failed",
		} {
			st, _, ok := rep.findCheck(wantFail)
			if !ok || st != "FAIL" {
				t.Fatalf("expected FAIL %s, got %+v", wantFail, rep.Checks)
			}
		}
		if st, _, ok := rep.findCheck("container.logs.zatca"); !ok || st != "WARN" {
			t.Fatalf("expected WARN container.logs.zatca, got %+v", rep.Checks)
		}
	})

	t.Run("human_readable_summary_and_next_steps", func(t *testing.T) {
		noRespSrv := startProbeFakeNATS(t, natsModeNoResponders, "zatca_daemon", cfgNatsPass)
		code, stdout, stderr := runAvailabilityScript(
			t,
			[]string{"NATS_USER=zatca_daemon", "NATS_PASSWORD=" + cfgNatsPass},
			"--nats-url", "nats://"+noRespSrv.addr,
			"--db-name", "tenant_dev",
			"--timeout", "1",
		)
		if code != 1 {
			t.Fatalf("exit code = %d; want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if strings.Contains(stdout+stderr, cfgNatsPass) {
			t.Fatalf("NATS_PASSWORD leaked in human-readable output")
		}
		for _, want := range []string{"FAIL | nats.onboard_probe.no_responder", "RESULT=UNAVAILABLE", "NEXT STEPS:"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("expected %q in human-readable output:\n%s", want, stdout)
			}
		}
	})
}
