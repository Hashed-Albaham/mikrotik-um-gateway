package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMaskUsername(t *testing.T) {
	cases := map[string]string{
		"0018067158": "00******58",
		"123456":     "12**56",
		"1234":       "****",
		"كرت1234":    "كر***34",
		"":           "",
	}
	for input, want := range cases {
		if got := maskUsername(input); got != want {
			t.Errorf("maskUsername(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestParsePlan(t *testing.T) {
	cases := []struct {
		name      string
		base      int64
		data      int64
		dataUnlim bool
		time      int64
		timeUnlim bool
	}{
		{name: "1000-1G-8h", base: 1000, data: 1000000000, time: 8 * 3600},
		{name: "1000-un-8h", base: 1000, dataUnlim: true, time: 8 * 3600},
		{name: "1000-1G-un", base: 1000, data: 1000000000, timeUnlim: true},
		{name: "500-500M-30m", base: 1000, data: 500000000, time: 1800},
		{name: "500-30m-500M", base: 1000, data: 500000000, time: 1800},
		{name: "500-500mb-30m", base: 1000, data: 500000000, time: 1800},
		{name: "1000-30m", base: 1000, data: 0, time: 1800},
		{name: "1000-30m-1G", base: 1000, data: 1000000000, time: 1800},
		{name: "2G-1d", base: 1000, data: 2000000000, time: 86400},
		{name: "1000-1.5G-08:30:00", base: 1000, data: 1500000000, time: 30600},
		{name: "1000-1G-1w2d03:15:40", base: 1000, data: 1000000000, time: 789340},
		{name: "Profilx-30G-3w2d30h2m1s", base: 1000, data: 30000000000, time: 2095321},
		{name: "Profilx-30GB-23d30h2m1s", base: 1000, data: 30000000000, time: 2095321},
		{name: "Profilx-30GGiB-3w2d30h2m1s", base: 1000, data: 30000000000, time: 2095321},
		{name: "Profilx-30GGiB-3w2d30h2m1s", base: 1024, data: 32212254720, time: 2095321},
		{name: "Profilx-30GiB-3w2d30h2m1s", base: 1000, data: 30000000000, time: 2095321},
		{name: "VIP-UN-UN", base: 1000, dataUnlim: true, timeUnlim: true},
		{name: "", base: 1000, data: 0, time: 0},
	}
	for _, tc := range cases {
		data, dataUnlim, span, timeUnlim := parsePlan(tc.name, tc.base)
		if data != tc.data || dataUnlim != tc.dataUnlim || span != tc.time || timeUnlim != tc.timeUnlim {
			t.Errorf("parsePlan(%q, %d) = (%d,%v,%d,%v), want (%d,%v,%d,%v)",
				tc.name, tc.base, data, dataUnlim, span, timeUnlim, tc.data, tc.dataUnlim, tc.time, tc.timeUnlim)
		}
	}
}

func TestParseValues(t *testing.T) {
	if got := parseSize("1.5G", 1000); got != 1500000000 {
		t.Errorf("parseSize(1.5G, 1000) = %d", got)
	}
	if got := parseSize("1.5G", 1024); got != 1610612736 {
		t.Errorf("parseSize(1.5G, 1024) = %d", got)
	}
	if got := parseSize("100.5 MiB", 1000); got != 105381888 {
		t.Errorf("parseSize(100.5 MiB, 1000) = %d, want 105381888", got)
	}
	if got := parseSize("1 GiB 200 MiB", 1000); got != 1283457024 {
		t.Errorf("parseSize(1 GiB 200 MiB, 1000) = %d, want 1283457024", got)
	}
	if got := parseSize("100 MB", 1000); got != 100000000 {
		t.Errorf("parseSize(100 MB, 1000) = %d", got)
	}
	if got := parseSize("512 B", 1000); got != 512 {
		t.Errorf("parseSize(512 B, 1000) = %d", got)
	}
	if got := parseSize("123456", 1000); got != 123456 {
		t.Errorf("parseSize(123456, 1000) = %d", got)
	}
	if got := parseSize("100MBxyz", 1000); got != 0 {
		t.Errorf("parseSize(100MBxyz, 1000) = %d, want 0", got)
	}
	if got := parseSpan("2h30m"); got != 9000 {
		t.Errorf("parseSpan(2h30m) = %d", got)
	}
	if got := parseSpan("08:30:00"); got != 30600 {
		t.Errorf("parseSpan(08:30:00) = %d", got)
	}
	if got := parseSpan("2d 03:15:40"); got != 184540 {
		t.Errorf("parseSpan(2d 03:15:40) = %d, want 184540", got)
	}
	if got := parseSpan("1w2d03:15:40"); got != 789340 {
		t.Errorf("parseSpan(1w2d03:15:40) = %d, want 789340", got)
	}
	if sec, ok := parseValidity("6h 30m"); !ok || sec != 23400 {
		t.Errorf("parseValidity(6h 30m) = (%d, %v), want (23400, true)", sec, ok)
	}
	if sec, ok := parseValidity("1w2d 03:15:40"); !ok || sec != 789340 {
		t.Errorf("parseValidity(1w2d 03:15:40) = (%d, %v), want (789340, true)", sec, ok)
	}
	if !isUnlimitedValidity("never") {
		t.Errorf("never validity must be unlimited")
	}
	if !isExpired(json.RawMessage("3")) {
		t.Errorf("state 3 must be expired")
	}
	if isExpired(json.RawMessage("1")) {
		t.Errorf("state 1 must be active")
	}
	if !isExpired(json.RawMessage(`"used"`)) {
		t.Errorf("state used must be expired")
	}
	if isExpired(json.RawMessage(`"running-active"`)) {
		t.Errorf("state running-active must be active")
	}
}

func TestLoadConfigAndTLS(t *testing.T) {
	t.Setenv("UM_TARGET_URL", "")
	t.Setenv("UM_PROTO", "http://")
	t.Setenv("UM_HOST", "10.0.0.1/")
	t.Setenv("UM_PORT", "8088")
	t.Setenv("UM_UNIT_BASE", "")
	t.Setenv("REQUEST_TIMEOUT_SECONDS", "0")
	t.Setenv("LOGOUT_DELAY_SECONDS", "0")

	c := loadConfig()
	if c.portalURL != "http://10.0.0.1:8088" {
		t.Errorf("portalURL = %q, want http://10.0.0.1:8088", c.portalURL)
	}
	if c.unitBase != 1000 {
		t.Errorf("default unitBase = %d, want 1000", c.unitBase)
	}
	if c.timeout != 8*time.Second {
		t.Errorf("timeout = %s, want 8s", c.timeout)
	}
	if c.logoutDelay != 0 {
		t.Errorf("logoutDelay = %s, want 0s", c.logoutDelay)
	}

	t.Setenv("UM_UNIT_BASE", "1024")
	if got := loadConfig().unitBase; got != 1024 {
		t.Errorf("unitBase=1024 got %d", got)
	}
	t.Setenv("UM_UNIT_BASE", "999")
	if got := loadConfig().unitBase; got != 1000 {
		t.Errorf("invalid unitBase got %d, want 1000", got)
	}

	t.Setenv("UM_INSECURE_SKIP_VERIFY", "true")
	client, err := newPortalClient()
	if err != nil {
		t.Fatalf("newPortalClient failed: %v", err)
	}
	if !client.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify {
		t.Errorf("UM_INSECURE_SKIP_VERIFY=true must set InsecureSkipVerify=true")
	}

	t.Setenv("UM_INSECURE_SKIP_VERIFY", "false")
	client, err = newPortalClient()
	if err != nil {
		t.Fatalf("newPortalClient failed: %v", err)
	}
	if client.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify {
		t.Errorf("UM_INSECURE_SKIP_VERIFY=false must set InsecureSkipVerify=false")
	}
}

// بوابة وهمية تحاكي اليوزر منجر كما هو في RouterOS v7.
func newFakePortal(t *testing.T, state json.RawMessage, expAfter string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var logouts atomic.Int64

	mux := http.NewServeMux()
	mux.HandleFunc("/um/api/login", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("username") != "0018067158" || r.PostForm.Get("password") != "secret" {
			writeTestJSON(w, http.StatusOK, map[string]any{"success": false})
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "um_session", Value: "token", Path: "/"})
		writeTestJSON(w, http.StatusOK, map[string]any{"success": true})
	})
	mux.HandleFunc("/um/api/getUser", func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("um_session"); err != nil {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "no session"})
			return
		}
		writeTestJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data": map[string]any{
				"username":    "0018067158",
				"download":    "100M",
				"upload":      "50M",
				"uptime":      "1h30m",
				"activeSess":  2,
				"sharedUsers": 1,
			},
		})
	})
	mux.HandleFunc("/um/api/getUserProfiles", func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("um_session"); err != nil {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"error": "no session"})
			return
		}
		writeTestJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data": map[string]any{"profiles": []any{map[string]any{
				"name": "1000-1G-8h", "profileId": 5, "state": state, "expAfter": expAfter,
			}}},
		})
	})
	mux.HandleFunc("/um/api/logout", func(w http.ResponseWriter, r *http.Request) {
		logouts.Add(1)
		writeTestJSON(w, http.StatusOK, map[string]any{"success": true})
	})

	portal := httptest.NewServer(mux)
	t.Cleanup(portal.Close)
	return portal, &logouts
}

func writeTestJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func startGateway(t *testing.T, portalURL string, logoutDelay time.Duration, unitBase int64) *httptest.Server {
	t.Helper()
	prev := cfg
	cfg = config{
		portalURL:   portalURL,
		listenAddr:  ":0",
		logoutDelay: logoutDelay,
		timeout:     5 * time.Second,
		unitBase:    unitBase,
	}
	t.Cleanup(func() { cfg = prev })

	front := httptest.NewServer(http.HandlerFunc(handleStatus))
	t.Cleanup(front.Close)
	return front
}

func TestStatusEndToEnd(t *testing.T) {
	portal, logouts := newFakePortal(t, json.RawMessage("1"), "6h 30m")
	front := startGateway(t, portal.URL, 50*time.Millisecond, 1000)

	response, err := http.Get(front.URL + "/api/user-status?user=0018067158&pass=secret")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.StatusCode, body)
	}
	text := string(body)
	if strings.Contains(text, "0018067158") || strings.Contains(text, "secret") {
		t.Fatalf("الاستجابة تحتوي بيانات حساسة: %s", text)
	}

	var payload statusResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if !payload.Success || payload.MaskedUsername != "00******58" {
		t.Errorf("payload = %+v", payload)
	}
	if payload.DataLeft != "850 MB" || payload.TotalData != "1 GB" {
		t.Errorf("data = %q / %q, want 850 MB / 1 GB", payload.DataLeft, payload.TotalData)
	}
	if payload.TimeLeft != "6h 30m" || payload.TotalTime != "8h" {
		t.Errorf("time = %q / %q", payload.TimeLeft, payload.TotalTime)
	}
	if payload.RemainingValidity != "6h 30m" {
		t.Errorf("remaining_validity = %q", payload.RemainingValidity)
	}
	if payload.ProfileState != "نشط" || payload.ProfileName != "1000-1G-8h" {
		t.Errorf("state/name = %q / %q", payload.ProfileState, payload.ProfileName)
	}
	if payload.ActiveSessions != 2 || payload.SharedUsers != 1 {
		t.Errorf("sessions = %d / %d", payload.ActiveSessions, payload.SharedUsers)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if logouts.Load() == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("لم يتم إغلاق الجلسة بعد المدة المحددة")
}

func TestStatusMikroTikMiBFormatAndProfilePriority(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/um/api/login", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"success": true})
	})
	mux.HandleFunc("/um/api/getUser", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data": map[string]any{
				"username":    "0018067158",
				"download":    "100 MiB",
				"upload":      "50 MiB",
				"uptime":      "1d 02:30:00",
				"activeSess":  1,
				"sharedUsers": 1,
			},
		})
	})
	mux.HandleFunc("/um/api/getUserProfiles", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data": map[string]any{"profiles": []any{
				map[string]any{"name": "1000-1G-8h", "state": 3, "expAfter": "0"},
				map[string]any{"name": "500-500M-1d", "state": "waiting", "expAfter": "1d"},
				map[string]any{"name": "Profilx-30G-3w2d30h2m1s", "state": "running-active", "expAfter": "never"},
			}},
		})
	})
	portal := httptest.NewServer(mux)
	t.Cleanup(portal.Close)

	front := startGateway(t, portal.URL, 0, 1000)
	resp, err := http.Get(front.URL + "/api/user-status?user=0018067158&pass=secret")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var payload statusResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if payload.ProfileName != "Profilx-30G-3w2d30h2m1s" || payload.ProfileState != "نشط" {
		t.Errorf("profile = %q / %q", payload.ProfileName, payload.ProfileState)
	}
	if payload.DataLeft != "29.8 GB" || payload.TotalData != "30 GB" {
		t.Errorf("data = %q / %q, want 29.8 GB / 30 GB", payload.DataLeft, payload.TotalData)
	}
	if payload.TimeLeft != "23d 3h" || payload.TotalTime != "24d 6h" {
		t.Errorf("time = %q / %q, want 23d 3h / 24d 6h", payload.TimeLeft, payload.TotalTime)
	}
	if payload.RemainingValidity != "غير محدود" {
		t.Errorf("remaining_validity = %q, want غير محدود", payload.RemainingValidity)
	}
}

func TestExpiredProfileAndErrors(t *testing.T) {
	portal, _ := newFakePortal(t, json.RawMessage("3"), "0")
	front := startGateway(t, portal.URL, 0, 1000)

	response, err := http.Get(front.URL + "/api/status?user=0018067158&pass=secret")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	var payload statusResponse
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if payload.ProfileState != "منتهي" || payload.TimeLeft != "0" || payload.RemainingValidity != "0" {
		t.Errorf("البروفايل المنتهي لم يُقرأ صحيحاً: %+v", payload)
	}

	// بدون رقم كرت
	resp, err := http.Get(front.URL + "/api/status")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("missing user status = %d, want 400", resp.StatusCode)
	}

	// كلمة مرور خاطئة
	resp, err = http.Get(front.URL + "/api/status?user=0018067158&pass=wrong")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("bad credentials status = %d, want 401", resp.StatusCode)
	}

	// إرسال كلمة المرور في جسم الطلب بدل الرابط
	resp, err = http.PostForm(front.URL+"/api/status", url.Values{"user": {"0018067158"}, "pass": {"secret"}})
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("POST status = %d, want 200", resp.StatusCode)
	}

	// فشل getUser عبر success=false يجب أن يعيد 502 وليس 200 باستهلاك صفر
	badMux := http.NewServeMux()
	badMux.HandleFunc("/um/api/login", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"success": true})
	})
	badMux.HandleFunc("/um/api/getUser", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"success": false})
	})
	badMux.HandleFunc("/um/api/getUserProfiles", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"success": false})
	})
	badPortal := httptest.NewServer(badMux)
	t.Cleanup(badPortal.Close)
	badFront := startGateway(t, badPortal.URL, 0, 1000)

	resp, err = http.Get(badFront.URL + "/api/status?user=0018067158&pass=secret")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("getUser success=false status = %d, want 502", resp.StatusCode)
	}
}
