package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type config struct {
	portalURL   string
	listenAddr  string
	logoutDelay time.Duration
	timeout     time.Duration
	unitBase    int64
}

var cfg = loadConfig()

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func envSeconds(key, fallback string) time.Duration {
	number, err := strconv.Atoi(env(key, fallback))
	if err != nil || number < 0 {
		number, _ = strconv.Atoi(fallback)
	}
	return time.Duration(number) * time.Second
}

func envUnitBase(key string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	switch raw {
	case "1000":
		return 1000
	case "1024":
		return 1024
	default:
		return fallback
	}
}

func loadConfig() config {
	target := strings.TrimSpace(os.Getenv("UM_TARGET_URL"))
	if target == "" {
		target = fmt.Sprintf("%s://%s:%s",
			strings.ToLower(env("UM_PROTO", "http")),
			env("UM_HOST", "192.168.216.1"),
			env("UM_PORT", "12008"))
	}
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = "http://" + target
	}

	listen := env("LISTEN_ADDR", "")
	if listen == "" {
		listen = ":" + env("PORT", "8080")
	}

	return config{
		portalURL:   strings.TrimRight(target, "/"),
		listenAddr:  listen,
		logoutDelay: envSeconds("LOGOUT_DELAY_SECONDS", "60"),
		timeout:     envSeconds("REQUEST_TIMEOUT_SECONDS", "8"),
		unitBase:    envUnitBase("UM_UNIT_BASE", 1000),
	}
}

type statusResponse struct {
	Success           bool   `json:"success"`
	MaskedUsername    string `json:"masked_username"`
	ProfileName       string `json:"profile_name,omitempty"`
	ProfileState      string `json:"profile_state"`
	DataLeft          string `json:"data_left"`
	TotalData         string `json:"total_data"`
	TimeLeft          string `json:"time_left"`
	TotalTime         string `json:"total_time"`
	RemainingValidity string `json:"remaining_validity"`
	UsedDownload      string `json:"used_download"`
	UsedUpload        string `json:"used_upload"`
	UsedUptime        string `json:"used_uptime"`
	ActiveSessions    int    `json:"active_sessions"`
	SharedUsers       int    `json:"shared_users"`
	Error             string `json:"error,omitempty"`
}

type accountResponse struct {
	Success bool `json:"success"`
	Data    struct {
		Username       string `json:"username"`
		Download       string `json:"download"`
		Upload         string `json:"upload"`
		Uptime         string `json:"uptime"`
		ActiveSessions int    `json:"activeSess"`
		SharedUsers    int    `json:"sharedUsers"`
	} `json:"data"`
}

type profileEntry struct {
	Name     string          `json:"name"`
	State    json.RawMessage `json:"state"`
	ExpAfter string          `json:"expAfter"`
}

type profilesResponse struct {
	Success bool `json:"success"`
	Data    struct {
		Profiles []profileEntry `json:"profiles"`
	} `json:"data"`
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	user := firstValue(r, "user", "username")
	password := firstValue(r, "pass", "password")
	if user == "" {
		writeJSON(w, http.StatusBadRequest, statusResponse{Success: false, Error: "المرجع user مطلوب"})
		return
	}

	client, err := newPortalClient()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, statusResponse{Success: false, Error: "تعذر تهيئة عميل البوابة"})
		return
	}

	if err := login(client, user, password); err != nil {
		log.Printf("فشل الدخول لـ %s: %v", maskUsername(user), err)
		writeJSON(w, http.StatusUnauthorized, statusResponse{
			Success: false, MaskedUsername: maskUsername(user), Error: err.Error(),
		})
		return
	}

	var (
		account    accountResponse
		profiles   profilesResponse
		accountErr error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		accountErr = getJSON(client, "/um/api/getUser", &account)
	}()
	go func() {
		defer wg.Done()
		_ = getJSON(client, "/um/api/getUserProfiles", &profiles)
	}()
	wg.Wait()

	client.CloseIdleConnections()
	scheduleLogout(client, user)

	if accountErr != nil {
		log.Printf("تعذر قراءة بيانات %s: %v", maskUsername(user), accountErr)
		writeJSON(w, http.StatusBadGateway, statusResponse{
			Success: false, MaskedUsername: maskUsername(user), Error: "تعذر قراءة البيانات من اليوزر منجر",
		})
		return
	}

	response := buildResponse(user, account, profiles)
	writeJSON(w, http.StatusOK, response)
	log.Printf("%s: المتبقي %s / %s", response.MaskedUsername, response.DataLeft, response.TimeLeft)
}

func firstValue(r *http.Request, keys ...string) string {
	if err := r.ParseForm(); err != nil {
		return ""
	}
	for _, key := range keys {
		if value := strings.TrimSpace(r.Form.Get(key)); value != "" {
			return value
		}
	}
	return ""
}

func newPortalClient() (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	verify := !strings.EqualFold(env("UM_INSECURE_SKIP_VERIFY", "true"), "false")
	return &http.Client{
		Jar:     jar,
		Timeout: cfg.timeout,
		Transport: &http.Transport{
			MaxIdleConns:        2,
			MaxIdleConnsPerHost: 2,
			DisableCompression:  true,
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: !verify}, //nolint:gosec
		},
	}, nil
}

func portalURL(path string) string { return cfg.portalURL + path }

func login(client *http.Client, user, password string) error {
	form := url.Values{"username": {user}, "password": {password}}
	response, err := client.PostForm(portalURL("/um/api/login"), form)
	if err != nil {
		return fmt.Errorf("تعذر الوصول إلى البوابة")
	}
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return fmt.Errorf("بيانات الدخول غير صحيحة")
	}
	var result struct {
		Success bool `json:"success"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return fmt.Errorf("رد غير مفهوم من البوابة")
	}
	if !result.Success {
		return fmt.Errorf("بيانات الدخول غير صحيحة")
	}
	return nil
}

func getJSON(client *http.Client, path string, target any) error {
	response, err := client.Get(portalURL(path))
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s أعاد الرمز %d", path, response.StatusCode)
	}
	return json.NewDecoder(response.Body).Decode(target)
}

func scheduleLogout(client *http.Client, user string) {
	if cfg.logoutDelay <= 0 {
		return
	}
	time.AfterFunc(cfg.logoutDelay, func() {
		body := strings.NewReader(url.Values{"username": {user}}.Encode())
		request, err := http.NewRequest(http.MethodPost, portalURL("/um/api/logout"), body)
		if err == nil {
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if response, err := client.Do(request.WithContext(ctx)); err == nil {
				_ = response.Body.Close()
			}
		}
		client.CloseIdleConnections()
	})
}

func buildResponse(user string, account accountResponse, profiles profilesResponse) statusResponse {
	download := parseSize(account.Data.Download, cfg.unitBase)
	upload := parseSize(account.Data.Upload, cfg.unitBase)
	uptime := parseSpan(account.Data.Uptime)

	response := statusResponse{
		Success:        true,
		MaskedUsername: maskUsername(firstNonEmpty(account.Data.Username, user)),
		ProfileState:   "غير معروف",
		UsedDownload:   account.Data.Download,
		UsedUpload:     account.Data.Upload,
		UsedUptime:     account.Data.Uptime,
		ActiveSessions: account.Data.ActiveSessions,
		SharedUsers:    account.Data.SharedUsers,
	}

	profile, expired := selectProfile(profiles.Data.Profiles)
	response.ProfileName = profile.Name
	switch {
	case expired:
		response.ProfileState = "منتهي"
	case profile.Name != "":
		response.ProfileState = "نشط"
	}

	dataLimit, dataUnlimited, timeLimit, timeUnlimited := parsePlan(profile.Name, cfg.unitBase)

	switch {
	case dataUnlimited:
		response.DataLeft, response.TotalData = "غير محدود", "غير محدود"
	case dataLimit > 0:
		response.DataLeft = formatBytes(remaining(dataLimit, download+upload), cfg.unitBase)
		response.TotalData = formatBytes(dataLimit, cfg.unitBase)
	default:
		response.DataLeft, response.TotalData = "غير معروف", "غير معروف"
	}

	switch {
	case timeUnlimited:
		response.TimeLeft, response.TotalTime = "غير محدود", "غير محدود"
	case timeLimit > 0:
		response.TimeLeft = formatSpan(remaining(timeLimit, uptime))
		response.TotalTime = formatSpan(timeLimit)
	default:
		response.TimeLeft, response.TotalTime = "غير معروف", "غير معروف"
	}

	response.RemainingValidity = response.TimeLeft
	if isUnlimited(profile.ExpAfter) {
		response.RemainingValidity = "غير محدود"
	} else if seconds, ok := parseValidity(profile.ExpAfter); ok {
		response.RemainingValidity = formatSpan(seconds)
	}

	if expired {
		response.ProfileState = "منتهي"
		response.TimeLeft, response.RemainingValidity = "0", "0"
	}
	return response
}

func selectProfile(profiles []profileEntry) (profileEntry, bool) {
	var expiredEntry profileEntry
	for _, candidate := range profiles {
		if !isExpired(candidate.State) {
			return candidate, false
		}
		if expiredEntry.Name == "" {
			expiredEntry = candidate
		}
	}
	return expiredEntry, expiredEntry.Name != ""
}

func remaining(limit, used int64) int64 {
	if used > limit {
		return 0
	}
	return limit - used
}

func isExpired(state json.RawMessage) bool {
	if len(state) == 0 {
		return false
	}
	var number int
	if err := json.Unmarshal(state, &number); err == nil {
		return number == 3
	}
	var text string
	if err := json.Unmarshal(state, &text); err == nil {
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "used", "expired", "stopped", "disabled":
			return true
		}
	}
	return false
}

var (
	reDataToken = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(tib|tb|gib|gb|mib|mb|kib|kb|t|g|m|k)`)
	reTimeToken = regexp.MustCompile(`(?i)(?:(\d+)w)?(?:(\d+)d)?(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?`)
)

func unitMultiplier(base int64, unit string) (int64, bool) {
	u := strings.ToUpper(strings.TrimSpace(unit))
	switch u {
	case "K", "KB", "KIB":
		return base, true
	case "M", "MB", "MIB":
		return base * base, true
	case "G", "GB", "GIB":
		return base * base * base, true
	case "T", "TB", "TIB":
		return base * base * base * base, true
	default:
		return 0, false
	}
}

func parsePlan(name string, base int64) (dataLimit int64, dataUnlimited bool, timeLimit int64, timeUnlimited bool) {
	parts := strings.FieldsFunc(name, func(r rune) bool {
		return r == '-' || r == '_' || r == '/' || r == ' ' || r == ','
	})

	for _, token := range parts {
		t := strings.TrimSpace(token)
		if t == "" {
			continue
		}
		if isUnlimited(t) {
			if dataLimit == 0 && !dataUnlimited {
				dataUnlimited = true
			} else {
				timeUnlimited = true
			}
			continue
		}
		if dataLimit == 0 && !dataUnlimited {
			if m := reDataToken.FindStringSubmatch(t); len(m) == 3 {
				if num, err := strconv.ParseFloat(m[1], 64); err == nil && num > 0 {
					if mult, ok := unitMultiplier(base, m[2]); ok {
						dataLimit = int64(num * float64(mult))
					}
				}
			}
		}
		if timeLimit == 0 && !timeUnlimited {
			if span, ok := parseTimeToken(t); ok {
				timeLimit = span
			}
		}
	}
	return dataLimit, dataUnlimited, timeLimit, timeUnlimited
}

func parseTimeToken(token string) (int64, bool) {
	text := strings.TrimSpace(token)
	if strings.Contains(text, ":") {
		return parseClock(text)
	}
	m := reTimeToken.FindStringSubmatch(text)
	if len(m) != 6 {
		return 0, false
	}
	var total int64
	matched := false
	weights := []int64{604800, 86400, 3600, 60, 1}
	for i := 1; i <= 5; i++ {
		if m[i] == "" {
			continue
		}
		v, err := strconv.ParseInt(m[i], 10, 64)
		if err != nil {
			return 0, false
		}
		total += v * weights[i-1]
		matched = true
	}
	return total, matched
}

func parseClock(text string) (int64, bool) {
	parts := strings.Split(text, ":")
	if len(parts) != 3 {
		return 0, false
	}
	hours, err1 := strconv.ParseInt(parts[0], 10, 64)
	minutes, err2 := strconv.ParseInt(parts[1], 10, 64)
	seconds, err3 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, false
	}
	return hours*3600 + minutes*60 + seconds, true
}

func parseSize(text string, base int64) int64 {
	s := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(text), ",", ""))
	if s == "" {
		return 0
	}
	if m := reDataToken.FindStringSubmatch(s); len(m) == 3 {
		if num, err := strconv.ParseFloat(m[1], 64); err == nil {
			if mult, ok := unitMultiplier(base, m[2]); ok {
				return int64(num * float64(mult))
			}
		}
	}
	if num, err := strconv.ParseFloat(s, 64); err == nil {
		return int64(num)
	}
	return 0
}

func parseSpan(text string) int64 {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(text), " ", ""))
	if s == "" {
		return 0
	}
	if span, ok := parseClock(s); ok {
		return span
	}
	span, _ := parseTimeToken(s)
	return span
}

func parseValidity(text string) (int64, bool) {
	text = strings.TrimSpace(text)
	if text == "" || text == "..." {
		return 0, false
	}
	if text == "-" || text == "0" {
		return 0, true
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if end, err := time.ParseInLocation(layout, text, time.Local); err == nil {
			seconds := int64(time.Until(end).Seconds())
			if seconds < 0 {
				seconds = 0
			}
			return seconds, true
		}
	}
	compact := strings.NewReplacer(" ", "", ",", "").Replace(strings.ToLower(text))
	span, ok := parseTimeToken(compact)
	return span, ok
}

func formatBytes(bytes int64, base int64) string {
	tb := base * base * base * base
	gb := base * base * base
	mb := base * base
	kb := base
	switch {
	case bytes >= tb:
		return formatUnit(float64(bytes)/float64(tb), "TB")
	case bytes >= gb:
		return formatUnit(float64(bytes)/float64(gb), "GB")
	case bytes >= mb:
		return fmt.Sprintf("%.0f MB", float64(bytes)/float64(mb))
	case bytes >= kb:
		return fmt.Sprintf("%.0f KB", float64(bytes)/float64(kb))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

func formatUnit(value float64, unit string) string {
	text := strings.TrimSuffix(strconv.FormatFloat(value, 'f', 1, 64), ".0")
	return text + " " + unit
}

func formatSpan(seconds int64) string {
	if seconds <= 0 {
		return "0"
	}
	days := seconds / 86400
	hours := (seconds % 86400) / 3600
	minutes := (seconds % 3600) / 60
	parts := make([]string, 0, 3)
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%dd", days))
	}
	if hours > 0 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
	}
	if minutes > 0 && days == 0 {
		parts = append(parts, fmt.Sprintf("%dm", minutes))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("%ds", seconds)
	}
	return strings.Join(parts, " ")
}

func maskUsername(user string) string {
	user = strings.TrimSpace(user)
	if user == "" {
		return ""
	}
	if len(user) <= 4 {
		return strings.Repeat("*", len(user))
	}
	return user[:2] + strings.Repeat("*", len(user)-4) + user[len(user)-2:]
}

func isUnlimited(token string) bool {
	switch strings.ToUpper(strings.TrimSpace(token)) {
	case "UN", "UNL", "UNLTD", "UNLIMITED", "INF", "INFINITE":
		return true
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func main() {
	http.HandleFunc("/api/user-status", handleStatus)
	http.HandleFunc("/api/status", handleStatus)
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	log.Printf("الخدمة على %s | بوابة اليوزر منجر: %s | الأساس: %d | تأخير الخروج: %s",
		cfg.listenAddr, cfg.portalURL, cfg.unitBase, cfg.logoutDelay)
	if err := http.ListenAndServe(cfg.listenAddr, nil); err != nil {
		log.Fatalf("توقفت الخدمة: %v", err)
	}
}
