// خدمة صغيرة تعمل عند الطلب فقط: تقرأ بيانات الكرت من بوابة User Manager في
// MikroTik RouterOS v7 وتعيد الرصيد المتبقي والوقت والصلاحية بصيغة JSON.
//
// لا حلقات خلفية ولا ذاكرة مؤقتة: كل طلب يفتح جلسة خاصة به، يقرأ البيانات في
// طلبين متوازيين، يحسب المتبقي، ثم يغلق الجلسة بعد مدة قصيرة قابلة للضبط.
// كل الإعدادات تُقرأ من متغيرات البيئة: العنوان، البروتوكول، البورت، المنفذ، أساس الوحدات.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"math"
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

// ---------------------------------------------------------------------------
// الإعدادات
// ---------------------------------------------------------------------------

type config struct {
	portalURL   string        // عنوان بوابة اليوزر منجر
	listenAddr  string        // منفذ الخدمة المحلية
	logoutDelay time.Duration // التأخير قبل إغلاق جلسة البوابة (0 لإلغاء الإغلاق)
	timeout     time.Duration // مهلة تسجيل الدخول والقراءة
	unitBase    int64         // أساس حساب الوحدات غير الثنائية: 1000 (افتراضي) أو 1024
}

var cfg = loadConfig()

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func envSeconds(key, fallback string, allowZero bool) time.Duration {
	number, err := strconv.Atoi(env(key, fallback))
	if err != nil || number < 0 || (!allowZero && number == 0) {
		number, _ = strconv.Atoi(fallback)
	}
	return time.Duration(number) * time.Second
}

func envUnitBase(key string, fallback int64) int64 {
	switch strings.TrimSpace(os.Getenv(key)) {
	case "1000":
		return 1000
	case "1024":
		return 1024
	default:
		return fallback
	}
}

func loadConfig() config {
	// العنوان: إما UM_TARGET_URL كاملاً، أو UM_PROTO + UM_HOST + UM_PORT.
	target := strings.TrimSpace(os.Getenv("UM_TARGET_URL"))
	if target == "" {
		proto := strings.TrimSuffix(strings.ToLower(env("UM_PROTO", "http")), "://")
		host := strings.Trim(env("UM_HOST", "192.168.216.1"), "/")
		port := strings.TrimSpace(env("UM_PORT", "12008"))
		target = fmt.Sprintf("%s://%s:%s", proto, host, port)
	}
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = "http://" + target
	}

	// منفذ الخدمة: LISTEN_ADDR أولاً، ثم PORT.
	listen := env("LISTEN_ADDR", "")
	if listen == "" {
		listen = ":" + env("PORT", "8080")
	}

	return config{
		portalURL:   strings.TrimRight(target, "/"),
		listenAddr:  listen,
		logoutDelay: envSeconds("LOGOUT_DELAY_SECONDS", "60", true),
		timeout:     envSeconds("REQUEST_TIMEOUT_SECONDS", "8", false),
		unitBase:    envUnitBase("UM_UNIT_BASE", 1000),
	}
}

// ---------------------------------------------------------------------------
// أشكال الاستجابة: ما يخرج للعميل، وما يصل من البوابة.
// ---------------------------------------------------------------------------

// flexString يقبل قيمة JSON نصية أو رقمية أو null لتجنب تعثر الفك إذا تغير نوع الحقل.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = flexString(s)
		return nil
	}
	var n json.Number
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&n); err == nil {
		if _, err := n.Float64(); err == nil {
			*f = flexString(n.String())
			return nil
		}
	}
	return fmt.Errorf("قيمة غير صالحة: %s", trimmed)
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

// GET /um/api/getUser
type accountResponse struct {
	Success bool `json:"success"`
	Data    struct {
		Username       string     `json:"username"`
		Download       flexString `json:"download"`
		Upload         flexString `json:"upload"`
		Uptime         flexString `json:"uptime"`
		ActiveSessions int        `json:"activeSess"`
		SharedUsers    int        `json:"sharedUsers"`
	} `json:"data"`
}

type profileEntry struct {
	Name     string          `json:"name"`
	State    json.RawMessage `json:"state"`
	ExpAfter flexString      `json:"expAfter"`
}

// GET /um/api/getUserProfiles
type profilesResponse struct {
	Success bool `json:"success"`
	Data    struct {
		Profiles []profileEntry `json:"profiles"`
	} `json:"data"`
}

// ---------------------------------------------------------------------------
// المعالج: دخول، قراءتان متوازيتان، حساب، ثم إغلاق مؤجل.
// ---------------------------------------------------------------------------

func handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if r.Method == http.MethodPost && r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	}
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, statusResponse{Success: false, Error: "صيغة الطلب غير صالحة"})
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

	masked := maskUsername(user)
	if statusCode, err := login(client, user, password); err != nil {
		log.Printf("فشل الدخول لـ %s: %v", masked, err)
		writeJSON(w, statusCode, statusResponse{
			Success: false, MaskedUsername: masked, Error: err.Error(),
		})
		return
	}

	// قراءتان متوازيتان: بيانات الكرت، والبروفايلات المرتبطة به.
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
		// فشل قراءة البروفايلات لا يُفشل الطلب: يُعاد ما توفر من بيانات.
		if err := getJSON(client, "/um/api/getUserProfiles", &profiles); err != nil || !profiles.Success {
			profiles.Data.Profiles = nil
		}
	}()
	wg.Wait()

	// إغلاق الاتصالات الخاملة فوراً حتى لا تبقى مفتوحة أثناء التأخير قبل الخروج.
	client.CloseIdleConnections()
	scheduleLogout(client, user, portalURL("/um/api/logout"))

	if accountErr != nil || !account.Success {
		if accountErr != nil {
			log.Printf("تعذر قراءة بيانات %s: %v", masked, accountErr)
		} else {
			log.Printf("البوابة رفضت قراءة بيانات %s (success=false)", masked)
		}
		writeJSON(w, http.StatusBadGateway, statusResponse{
			Success: false, MaskedUsername: masked, Error: "تعذر قراءة البيانات من اليوزر منجر",
		})
		return
	}

	response := buildResponse(user, account, profiles)
	writeJSON(w, http.StatusOK, response)
	log.Printf("%s: المتبقي %s / %s", response.MaskedUsername, response.DataLeft, response.TimeLeft)
}

func firstValue(r *http.Request, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(r.Form.Get(key)); value != "" {
			return value
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// التعامل مع البوابة
// ---------------------------------------------------------------------------

func newPortalClient() (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	// بوابة الراوتر عادةً بشهادة موقعة ذاتياً؛ UM_INSECURE_SKIP_VERIFY=false لإلزام التحقق.
	skipVerify := !strings.EqualFold(env("UM_INSECURE_SKIP_VERIFY", "true"), "false")
	return &http.Client{
		Jar:     jar,
		Timeout: cfg.timeout,
		Transport: &http.Transport{
			MaxIdleConns:        2,
			MaxIdleConnsPerHost: 2,
			DisableCompression:  true,
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: skipVerify}, //nolint:gosec
		},
	}, nil
}

func portalURL(path string) string { return cfg.portalURL + path }

// تسجيل الدخول يُرسل بصيغة نموذج كما تتوقع البوابة.
func login(client *http.Client, user, password string) (int, error) {
	form := url.Values{"username": {user}, "password": {password}}
	response, err := client.PostForm(portalURL("/um/api/login"), form)
	if err != nil {
		return http.StatusBadGateway, fmt.Errorf("تعذر الوصول إلى البوابة")
	}
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return http.StatusUnauthorized, fmt.Errorf("بيانات الدخول غير صحيحة")
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return http.StatusBadGateway, fmt.Errorf("البوابة أعادت الرمز %d", response.StatusCode)
	}
	var result struct {
		Success bool `json:"success"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return http.StatusBadGateway, fmt.Errorf("رد غير مفهوم من البوابة")
	}
	if !result.Success {
		return http.StatusUnauthorized, fmt.Errorf("بيانات الدخول غير صحيحة")
	}
	return 0, nil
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

// إغلاق الجلسة بعد مدة قصيرة، بمؤقت واحد فقط لكل طلب وبعنوان ملتقط محلياً لتفادي سباق البيانات.
func scheduleLogout(client *http.Client, user, logoutURL string) {
	delay := cfg.logoutDelay
	if delay <= 0 {
		return
	}
	time.AfterFunc(delay, func() {
		body := strings.NewReader(url.Values{"username": {user}}.Encode())
		request, err := http.NewRequest(http.MethodPost, logoutURL, body)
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

// ---------------------------------------------------------------------------
// الحساب
// ---------------------------------------------------------------------------

func buildResponse(user string, account accountResponse, profiles profilesResponse) statusResponse {
	base := normalizeBase(cfg.unitBase)
	rawDownload := string(account.Data.Download)
	rawUpload := string(account.Data.Upload)
	rawUptime := string(account.Data.Uptime)

	download := parseSize(rawDownload, base)
	upload := parseSize(rawUpload, base)
	uptime := parseSpan(rawUptime)

	response := statusResponse{
		Success:        true,
		MaskedUsername: maskUsername(firstNonEmpty(account.Data.Username, user)),
		ProfileState:   "غير معروف",
		UsedDownload:   rawDownload,
		UsedUpload:     rawUpload,
		UsedUptime:     rawUptime,
		ActiveSessions: account.Data.ActiveSessions,
		SharedUsers:    account.Data.SharedUsers,
	}

	// يُفضَّل البروفايل النشط فعلياً ثم المنتظر، ثم المنتهي إذا كانت كلها منتهية.
	profile, expired := selectProfile(profiles.Data.Profiles)
	response.ProfileName = profile.Name
	switch {
	case expired:
		response.ProfileState = "منتهي"
	case profile.Name != "":
		response.ProfileState = "نشط"
	}

	dataLimit, dataUnlimited, timeLimit, timeUnlimited := parsePlan(profile.Name, base)

	switch {
	case dataUnlimited:
		response.DataLeft, response.TotalData = "غير محدود", "غير محدود"
	case dataLimit > 0:
		used := safeAdd(download, upload)
		response.DataLeft = formatBytes(remaining(dataLimit, used), base)
		response.TotalData = formatBytes(dataLimit, base)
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

	// الصلاحية المتبقية: من البوابة إن وُجدت، وإلا ما تبقى من وقت الخطة.
	expAfter := string(profile.ExpAfter)
	response.RemainingValidity = response.TimeLeft
	if isUnlimitedValidity(expAfter) {
		response.RemainingValidity = "غير محدود"
	} else if seconds, ok := parseValidity(expAfter); ok {
		response.RemainingValidity = formatSpan(seconds)
	}

	if expired {
		response.ProfileState = "منتهي"
		response.TimeLeft, response.RemainingValidity = "0", "0"
	}
	return response
}

func selectProfile(profiles []profileEntry) (profileEntry, bool) {
	var (
		activeEntry  profileEntry
		waitingEntry profileEntry
		expiredEntry profileEntry
		hasActive    bool
		hasWaiting   bool
		hasExpired   bool
	)
	for _, candidate := range profiles {
		if isExpired(candidate.State) {
			if !hasExpired {
				expiredEntry, hasExpired = candidate, true
			}
			continue
		}
		if isRunningActive(candidate.State) {
			if !hasActive {
				activeEntry, hasActive = candidate, true
			}
			continue
		}
		if !hasWaiting {
			waitingEntry, hasWaiting = candidate, true
		}
	}
	switch {
	case hasActive:
		return activeEntry, false
	case hasWaiting:
		return waitingEntry, false
	case hasExpired:
		return expiredEntry, true
	default:
		return profileEntry{}, false
	}
}

func isRunningActive(state json.RawMessage) bool {
	if len(state) == 0 {
		return false
	}
	var text string
	if err := json.Unmarshal(state, &text); err == nil {
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "running-active", "running", "active":
			return true
		}
	}
	return false
}

// حالة البروفايل: 3 أو used/expired/stopped/disabled تعني مستهلك/منتهي في اليوزر منجر.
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

func remaining(limit, used int64) int64 {
	if used < 0 {
		used = 0
	}
	if used >= limit {
		return 0
	}
	return limit - used
}

func safeAdd(a, b int64) int64 {
	if a < 0 {
		a = 0
	}
	if b < 0 {
		b = 0
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func normalizeBase(base int64) int64 {
	if base == 1024 {
		return 1024
	}
	return 1000
}

// ---------------------------------------------------------------------------
// تحليل صيغة البروفايل: مثل 1000-1G-8h أو Profilx-30GGiB-3w2d30h2m1s
// ---------------------------------------------------------------------------

var (
	// يرفض حرف m الصغير المفرد حتى لا تتحول 30m إلى 30 MB، ويقبل M/K/G/T وKB/MB/GB/TB وKiB/MiB/GiB/TiB وGGiB...
	reDataTokenPlan = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*(T|G|M|K|t|g|k|(?:[Tt][Tt]?|[Gg][Gg]?|[Mm][Mm]?|[Kk][Kk]?)(?:[iI][bB]|[bB]))$`)
	reSizePart      = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(ttib|ggib|mmib|kkib|tib|gib|mib|kib|ttb|ggb|mmb|kkb|tb|gb|mb|kb|t|g|m|k|bytes|byte|b)`)
	reClockSuffix   = regexp.MustCompile(`(\d+:\d{1,2}:\d{1,2})$`)
)

func unitMultiplier(base int64, unit string) (int64, bool) {
	b := normalizeBase(base)
	switch strings.ToUpper(strings.TrimSpace(unit)) {
	case "K", "KB", "KKB", "KIB", "KKIB":
		return b, true
	case "M", "MB", "MMB", "MIB", "MMIB":
		return b * b, true
	case "G", "GB", "GGB", "GIB", "GGIB":
		return b * b * b, true
	case "T", "TB", "TTB", "TIB", "TTIB":
		return b * b * b * b, true
	default:
		return 0, false
	}
}

func scaleFloat(num float64, mult int64) (int64, bool) {
	if num < 0 || math.IsNaN(num) || math.IsInf(num, 0) || mult <= 0 {
		return 0, false
	}
	val := num * float64(mult)
	if math.IsNaN(val) || math.IsInf(val, 0) || val >= float64(math.MaxInt64) {
		return 0, false
	}
	return int64(math.Round(val)), true
}

// parsePlan يستخرج حدود البيانات والوقت من اسم البروفايل باستخدام أساس base (1000 أو 1024).
// بعد مطابقة كل نوع يُنفَّذ continue لمنع تداخل 500M مع 500m.
func parsePlan(name string, base int64) (dataLimit int64, dataUnlimited bool, timeLimit int64, timeUnlimited bool) {
	b := normalizeBase(base)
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
			} else if timeLimit == 0 && !timeUnlimited {
				timeUnlimited = true
			}
			continue
		}
		if size, ok := parseDataToken(t, b); ok {
			if dataLimit == 0 && !dataUnlimited {
				dataLimit = size
			}
			continue
		}
		if span, ok := parseTimeToken(t); ok {
			if timeLimit == 0 && !timeUnlimited {
				timeLimit = span
			}
			continue
		}
	}
	return dataLimit, dataUnlimited, timeLimit, timeUnlimited
}

func parseDataToken(token string, base int64) (int64, bool) {
	m := reDataTokenPlan.FindStringSubmatch(strings.TrimSpace(token))
	if len(m) != 3 {
		return 0, false
	}
	num, err := strconv.ParseFloat(m[1], 64)
	if err != nil || num <= 0 {
		return 0, false
	}
	mult, ok := unitMultiplier(base, m[2])
	if !ok {
		return 0, false
	}
	return scaleFloat(num, mult)
}

// parseTimeToken يقبل "8h" و"30m" و"3w2d30h2m1s" و"08:30:00" و"1w2d03:15:40" (أحرف صغيرة فقط للوحدات).
func parseTimeToken(token string) (int64, bool) {
	text := strings.TrimSpace(token)
	if text == "" {
		return 0, false
	}
	if strings.Contains(text, ":") {
		loc := reClockSuffix.FindStringIndex(text)
		if loc == nil {
			return 0, false
		}
		clockSec, ok := parseClock(text[loc[0]:loc[1]])
		if !ok {
			return 0, false
		}
		prefix := strings.ReplaceAll(strings.TrimSpace(text[:loc[0]]), " ", "")
		if prefix == "" {
			return clockSec, true
		}
		prefixSec, ok := parseSpanUnits(prefix)
		if !ok || prefixSec > math.MaxInt64-clockSec {
			return 0, false
		}
		return prefixSec + clockSec, true
	}
	return parseSpanUnits(text)
}

func parseClock(text string) (int64, bool) {
	parts := strings.Split(text, ":")
	if len(parts) != 3 {
		return 0, false
	}
	hours, err1 := strconv.ParseInt(parts[0], 10, 64)
	minutes, err2 := strconv.ParseInt(parts[1], 10, 64)
	seconds, err3 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || hours < 0 || minutes < 0 || seconds < 0 {
		return 0, false
	}
	if hours > math.MaxInt64/3600 {
		return 0, false
	}
	total := hours * 3600
	if minutes > (math.MaxInt64-total)/60 {
		return 0, false
	}
	total += minutes * 60
	if seconds > math.MaxInt64-total {
		return 0, false
	}
	return total + seconds, true
}

func parseSpanUnits(text string) (int64, bool) {
	if text == "" {
		return 0, false
	}
	var total, number int64
	hasNumber, matched := false, false
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case isDigit(c):
			d := int64(c - '0')
			if number > (math.MaxInt64-d)/10 {
				return 0, false
			}
			number = number*10 + d
			hasNumber = true
		case c == 'w' || c == 'd' || c == 'h' || c == 'm' || c == 's':
			if !hasNumber {
				return 0, false
			}
			var weight int64
			switch c {
			case 'w':
				weight = 604800
			case 'd':
				weight = 86400
			case 'h':
				weight = 3600
			case 'm':
				weight = 60
			case 's':
				weight = 1
			}
			if number > math.MaxInt64/weight {
				return 0, false
			}
			add := number * weight
			if total > math.MaxInt64-add {
				return 0, false
			}
			total += add
			number, hasNumber, matched = 0, false, true
		default:
			return 0, false
		}
	}
	if hasNumber || !matched {
		return 0, false
	}
	return total, true
}

// ---------------------------------------------------------------------------
// أدوات التحويل والتنسيق
// ---------------------------------------------------------------------------

// parseSize يحوّل قيم الاستهلاك القادمة من الراوتر إلى بايت.
// وحدات IEC الصريحة (KiB/MiB/GiB/TiB) تُحسب دائماً بأساس 1024 كما يخرجها RouterOS v7،
// بينما K/M/G/T وKB/MB/GB/TB تُحسب بأساس base (UM_UNIT_BASE).
func parseSize(text string, base int64) int64 {
	s := strings.ReplaceAll(strings.TrimSpace(text), ",", "")
	if s == "" {
		return 0
	}
	if num, err := strconv.ParseFloat(s, 64); err == nil {
		if val, ok := scaleFloat(num, 1); ok {
			return val
		}
		return 0
	}

	b := normalizeBase(base)
	matches := reSizePart.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return 0
	}

	var total int64
	lastEnd := 0
	for _, idx := range matches {
		if strings.TrimSpace(s[lastEnd:idx[0]]) != "" {
			return 0
		}
		num, err := strconv.ParseFloat(s[idx[2]:idx[3]], 64)
		if err != nil {
			return 0
		}
		unit := strings.ToUpper(s[idx[4]:idx[5]])
		var mult int64
		if unit == "B" || unit == "BYTE" || unit == "BYTES" {
			mult = 1
		} else {
			effectiveBase := b
			if strings.HasSuffix(unit, "IB") {
				effectiveBase = 1024
			}
			var ok bool
			mult, ok = unitMultiplier(effectiveBase, unit)
			if !ok {
				return 0
			}
		}
		add, ok := scaleFloat(num, mult)
		if !ok || total > math.MaxInt64-add {
			return 0
		}
		total += add
		lastEnd = idx[1]
	}
	if strings.TrimSpace(s[lastEnd:]) != "" {
		return 0
	}
	return total
}

// parseSpan يحوّل "2h30m" أو "1d" أو "08:30:00" أو "1w2d 03:15:40" إلى ثوانٍ.
func parseSpan(text string) int64 {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(text), " ", ""))
	if s == "" {
		return 0
	}
	span, _ := parseTimeToken(s)
	return span
}

// parseValidity يقرأ expAfter: مدة متبقية أو تاريخ انتهاء (بما في ذلك صيغة RouterOS).
func parseValidity(text string) (int64, bool) {
	text = strings.TrimSpace(text)
	if text == "" || text == "..." {
		return 0, false
	}
	if text == "-" || text == "0" {
		return 0, true
	}

	candidate := text
	if len(candidate) >= 4 && candidate[3] == '/' && candidate[0] >= 'a' && candidate[0] <= 'z' {
		candidate = strings.ToUpper(candidate[:1]) + candidate[1:]
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"Jan/02/2006 15:04:05",
		"Jan/2/2006 15:04:05",
	}
	for _, layout := range layouts {
		if end, err := time.ParseInLocation(layout, candidate, time.Local); err == nil {
			seconds := int64(time.Until(end).Seconds())
			if seconds < 0 {
				seconds = 0
			}
			return seconds, true
		}
	}

	compact := strings.NewReplacer(" ", "", ",", "").Replace(strings.ToLower(text))
	return parseTimeToken(compact)
}

func formatBytes(bytes int64, base int64) string {
	if bytes < 0 {
		bytes = 0
	}
	b := normalizeBase(base)
	tb := b * b * b * b
	gb := b * b * b
	mb := b * b
	kb := b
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

// إخفاء رقم الكرت بأمان مع UTF-8: 0018067158 تصبح 00******58
func maskUsername(user string) string {
	runes := []rune(strings.TrimSpace(user))
	if len(runes) == 0 {
		return ""
	}
	if len(runes) <= 4 {
		return strings.Repeat("*", len(runes))
	}
	return string(runes[:2]) + strings.Repeat("*", len(runes)-4) + string(runes[len(runes)-2:])
}

func isUnlimited(token string) bool {
	switch strings.ToUpper(strings.TrimSpace(token)) {
	case "UN", "UNL", "UNLTD", "UNLIMITED", "INF", "INFINITE":
		return true
	}
	return false
}

func isUnlimitedValidity(token string) bool {
	return isUnlimited(token) || strings.EqualFold(strings.TrimSpace(token), "never")
}

func isDigit(char byte) bool { return char >= '0' && char <= '9' }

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

// ---------------------------------------------------------------------------
// التشغيل
// ---------------------------------------------------------------------------

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/user-status", handleStatus)
	mux.HandleFunc("/api/status", handleStatus)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	server := &http.Server{
		Addr:              cfg.listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	log.Printf("الخدمة على %s | بوابة اليوزر منجر: %s | الأساس: %d | تأخير الخروج: %s",
		cfg.listenAddr, cfg.portalURL, cfg.unitBase, cfg.logoutDelay)
	if err := server.ListenAndServe(); err != nil {
		log.Fatalf("توقفت الخدمة: %v", err)
	}
}
