// خدمة صغيرة تعمل عند الطلب فقط: تقرأ بيانات الكرت من بوابة User Manager في
// MikroTik RouterOS v7 وتعيد الرصيد المتبقي والوقت والصلاحية بصيغة JSON.
//
// لا حلقات خلفية ولا ذاكرة مؤقتة: كل طلب يفتح جلسة خاصة به، يقرأ البيانات في
// طلبين متوازيين، يحسب المتبقي، ثم يغلق الجلسة بعد مدة قصيرة قابلة للضبط.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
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
	logoutDelay time.Duration // التأخير قبل إغلاق جلسة البوابة
	timeout     time.Duration // مهلة تسجيل الدخول والقراءة
	unitBase    int64         // أساس حساب الوحدات: 1000 (افتراضي) أو 1024
}

var cfg = loadConfig()

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func envDuration(key, fallback string) time.Duration {
	raw := env(key, fallback)
	if seconds, err := strconv.Atoi(raw); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if d, err := time.ParseDuration(raw); err == nil && d >= 0 {
		return d
	}
	number, _ := strconv.Atoi(fallback)
	return time.Duration(number) * time.Second
}

func envBool(key string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	default:
		return fallback
	}
}

func envUnitBase(key string, fallback int64) int64 {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1000", "si", "dec", "decimal":
		return 1000
	case "1024", "iec", "bin", "binary":
		return 1024
	default:
		return fallback
	}
}

func normalizeBase(base int64) int64 {
	if base == 1024 {
		return 1024
	}
	return 1000
}

func loadConfig() config {
	target := strings.TrimSpace(os.Getenv("UM_TARGET_URL"))
	if target == "" {
		target = fmt.Sprintf("%s://%s:%s",
			strings.ToLower(strings.TrimSuffix(env("UM_PROTO", "http"), "://")),
			strings.Trim(env("UM_HOST", "192.168.216.1"), "/"),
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
		logoutDelay: envDuration("LOGOUT_DELAY_SECONDS", "60"),
		timeout:     envDuration("REQUEST_TIMEOUT_SECONDS", "8"),
		unitBase:    envUnitBase("UM_UNIT_BASE", 1000),
	}
}

// ---------------------------------------------------------------------------
// أنواع JSON مرنة تقبل نصاً أو رقماً أو منطقياً أو null دون فشل في فك الترميز.
// ---------------------------------------------------------------------------

type flexString string

func (s *flexString) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*s = ""
		return nil
	}
	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		*s = flexString(strings.TrimSpace(str))
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(data, &num); err == nil {
		*s = flexString(num.String())
		return nil
	}
	var b bool
	if err := json.Unmarshal(data, &b); err == nil {
		*s = flexString(strconv.FormatBool(b))
		return nil
	}
	*s = flexString(strings.Trim(trimmed, `"`))
	return nil
}

type flexInt int

func (n *flexInt) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*n = 0
		return nil
	}
	var i int
	if err := json.Unmarshal(data, &i); err == nil {
		*n = flexInt(i)
		return nil
	}
	var f float64
	if err := json.Unmarshal(data, &f); err == nil {
		*n = flexInt(int(math.Round(f)))
		return nil
	}
	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		str = normalizeCommon(str)
		if v, err := strconv.Atoi(str); err == nil {
			*n = flexInt(v)
			return nil
		}
		if f, err := strconv.ParseFloat(str, 64); err == nil {
			*n = flexInt(int(math.Round(f)))
			return nil
		}
	}
	*n = 0
	return nil
}

type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*b = false
		return nil
	}
	var v bool
	if err := json.Unmarshal(data, &v); err == nil {
		*b = flexBool(v)
		return nil
	}
	var num float64
	if err := json.Unmarshal(data, &num); err == nil {
		*b = flexBool(num != 0)
		return nil
	}
	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		switch strings.ToLower(strings.TrimSpace(str)) {
		case "true", "1", "yes", "ok", "success":
			*b = true
		default:
			*b = false
		}
		return nil
	}
	*b = false
	return nil
}

// ---------------------------------------------------------------------------
// أشكال الاستجابة: ما يخرج للعميل، وما يصل من البوابة.
// ---------------------------------------------------------------------------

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
	Success flexBool `json:"success"`
	Data    struct {
		Username       flexString `json:"username"`
		Download       flexString `json:"download"`
		Upload         flexString `json:"upload"`
		Uptime         flexString `json:"uptime"`
		ActiveSessions flexInt    `json:"activeSess"`
		SharedUsers    flexInt    `json:"sharedUsers"`
	} `json:"data"`
}

type profileEntry struct {
	Name     flexString      `json:"name"`
	State    json.RawMessage `json:"state"`
	ExpAfter flexString      `json:"expAfter"`
}

// GET /um/api/getUserProfiles (يقبل data.profiles أو data كمصفوفة أو profiles مباشرة).
type profilesResponse struct {
	Success flexBool `json:"success"`
	Data    struct {
		Profiles []profileEntry `json:"profiles"`
	} `json:"data"`
}

func (p *profilesResponse) UnmarshalJSON(data []byte) error {
	var wrapped struct {
		Success  flexBool        `json:"success"`
		Data     json.RawMessage `json:"data"`
		Profiles []profileEntry  `json:"profiles"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return err
	}
	p.Success = wrapped.Success
	if len(wrapped.Profiles) > 0 {
		p.Data.Profiles = wrapped.Profiles
		return nil
	}
	trimmed := strings.TrimSpace(string(wrapped.Data))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		return json.Unmarshal(wrapped.Data, &p.Data.Profiles)
	}
	return json.Unmarshal(wrapped.Data, &p.Data)
}

// ---------------------------------------------------------------------------
// المعالج: دخول، قراءتان متوازيتان، حساب، ثم إغلاق مؤجل.
// ---------------------------------------------------------------------------

func handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	user, password := extractCredentials(r)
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

func extractCredentials(r *http.Request) (user, password string) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "multipart/form-data") {
		_ = r.ParseMultipartForm(1 << 16)
	} else {
		_ = r.ParseForm()
	}

	user = firstFormValue(r, "user", "username")
	password = firstFormValue(r, "pass", "password")

	if r.Body != nil && (strings.Contains(ct, "application/json") || (user == "" && r.Method == http.MethodPost)) {
		var body struct {
			User     flexString `json:"user"`
			Username flexString `json:"username"`
			Pass     flexString `json:"pass"`
			Password flexString `json:"password"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err == nil {
			if user == "" {
				user = firstNonEmpty(string(body.User), string(body.Username))
			}
			if password == "" {
				password = firstNonEmpty(string(body.Pass), string(body.Password))
			}
		}
	}
	return strings.TrimSpace(user), strings.TrimSpace(password)
}

func firstFormValue(r *http.Request, keys ...string) string {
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
	skipVerify := envBool("UM_INSECURE_SKIP_VERIFY", true)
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
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("رد غير متوقع من البوابة (%d)", response.StatusCode)
	}
	var result struct {
		Success flexBool `json:"success"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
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
	return json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(target)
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

// ---------------------------------------------------------------------------
// الحساب وبناء الاستجابة
// ---------------------------------------------------------------------------

func buildResponse(user string, account accountResponse, profiles profilesResponse) statusResponse {
	base := normalizeBase(cfg.unitBase)
	rawDownload := string(account.Data.Download)
	rawUpload := string(account.Data.Upload)
	rawUptime := string(account.Data.Uptime)

	download := parseSize(rawDownload, base)
	upload := parseSize(rawUpload, base)
	usedData := addSafe(download, upload)
	uptime := parseSpan(rawUptime)

	response := statusResponse{
		Success:        true,
		MaskedUsername: maskUsername(firstNonEmpty(string(account.Data.Username), user)),
		ProfileState:   "غير معروف",
		UsedDownload:   rawDownload,
		UsedUpload:     rawUpload,
		UsedUptime:     rawUptime,
		ActiveSessions: int(account.Data.ActiveSessions),
		SharedUsers:    int(account.Data.SharedUsers),
	}

	profile, expired := selectProfile(profiles.Data.Profiles)
	profileName := string(profile.Name)
	expAfter := string(profile.ExpAfter)
	response.ProfileName = profileName
	switch {
	case expired:
		response.ProfileState = "منتهي"
	case profileName != "":
		response.ProfileState = "نشط"
	}

	dataLimit, dataUnlimited, timeLimit, timeUnlimited := parsePlan(profileName, base)

	switch {
	case dataUnlimited:
		response.DataLeft, response.TotalData = "غير محدود", "غير محدود"
	case dataLimit > 0:
		response.DataLeft = formatRemainingBytes(remaining(dataLimit, usedData), dataLimit, base)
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

	response.RemainingValidity = response.TimeLeft
	if isUnlimited(expAfter) {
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
	var expiredEntry profileEntry
	hasExpired := false
	for _, candidate := range profiles {
		if !isExpired(candidate.State) {
			return candidate, false
		}
		if !hasExpired {
			expiredEntry = candidate
			hasExpired = true
		}
	}
	return expiredEntry, hasExpired
}

func addSafe(a, b int64) int64 {
	if a > 0 && b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

func remaining(limit, used int64) int64 {
	if used >= limit {
		return 0
	}
	return limit - used
}

// حالة البروفايل: 3 أو نص يشير إلى الاستهلاك/الانتهاء في اليوزر منجر.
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
		s := strings.ToLower(strings.TrimSpace(normalizeCommon(text)))
		if num, err := strconv.Atoi(s); err == nil {
			return num == 3
		}
		switch s {
		case "used", "expired", "stopped", "disabled", "inactive", "منتهي", "مستخدم", "موقوف", "معطل":
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// التطبيع ودعم الصيغ العربية والأجنبية والمركبة
// ---------------------------------------------------------------------------

var (
	commonReplacer = strings.NewReplacer(
		"\u0660", "0", "\u0661", "1", "\u0662", "2", "\u0663", "3", "\u0664", "4",
		"\u0665", "5", "\u0666", "6", "\u0667", "7", "\u0668", "8", "\u0669", "9",
		"\u06f0", "0", "\u06f1", "1", "\u06f2", "2", "\u06f3", "3", "\u06f4", "4",
		"\u06f5", "5", "\u06f6", "6", "\u06f7", "7", "\u06f8", "8", "\u06f9", "9",
		"\u066b", ".", "\u066c", ",", "\u060c", ",",
		"\u00a0", " ", "\u200e", "", "\u200f", "", "\u061c", "",
	)

	arabicUnitReplacer = strings.NewReplacer(
		"غير محدود", " unlimited ",
		"غيرمحدود", " unlimited ",
		"لا محدود", " unlimited ",
		"لامحدود", " unlimited ",
		"مفتوح", " unlimited ",
		"تيرابايت", " TB ",
		"تيرا بايت", " TB ",
		"تيرا", " TB ",
		"جيجابايت", " GB ",
		"جيجا بايت", " GB ",
		"غيغابايت", " GB ",
		"غيغا بايت", " GB ",
		"قيقابايت", " GB ",
		"قيقا بايت", " GB ",
		"جيجا", " GB ",
		"غيغا", " GB ",
		"قيقا", " GB ",
		"ميجابايت", " MB ",
		"ميجا بايت", " MB ",
		"ميغابايت", " MB ",
		"ميغا بايت", " MB ",
		"ميجا", " MB ",
		"ميغا", " MB ",
		"كيلوبايت", " KB ",
		"كيلو بايت", " KB ",
		"كيلو", " KB ",
		"بايت", " B ",
		"أسابيع", "w",
		"اسابيع", "w",
		"أسبوع", "w",
		"اسبوع", "w",
		"أشهر", "mo",
		"اشهر", "mo",
		"شهور", "mo",
		"شهر", "mo",
		"سنوات", "y",
		"سنة", "y",
		"سنه", "y",
		"أعوام", "y",
		"اعوام", "y",
		"عام", "y",
		"أيام", "d",
		"ايام", "d",
		"يوم", "d",
		"ساعات", "h",
		"ساعة", "h",
		"ساعه", "h",
		"دقائق", "m",
		"دقيقة", "m",
		"دقيقه", "m",
		"ثواني", "s",
		"ثانية", "s",
		"ثانيه", "s",
		"ثوان", "s",
	)

	// داخل اسم البروفايل: يحمي 'm' الصغيرة للوقت ويسمح بـ M/MB/MiB/GB/GiB/GGiB/KB/TB/PB/B للبيانات.
	reDataInPlan = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*((?i:p+b?ib|p+bytes?|p+bs?|p+b|t+b?ib|t+bytes?|t+bs?|t+b|g+b?ib|g+bytes?|g+bs?|g+b|m+b?ib|m+bytes?|m+bs?|m+b|k+b?ib|k+bytes?|k+bs?|k+b|bytes?|p+|t+|g+|k+)|M+|B)`)

	// داخل حقول الاستهلاك (download/upload): يقبل أيضاً m الصغيرة لأن الحقل دائماً حجم بيانات.
	reSizeToken = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*((?i:p+b?ib|p+bytes?|p+bs?|p+b|t+b?ib|t+bytes?|t+bs?|t+b|g+b?ib|g+bytes?|g+bs?|g+b|m+b?ib|m+bytes?|m+bs?|m+b|k+b?ib|k+bytes?|k+bs?|k+b|bytes?|p+|t+|g+|m+|k+|b))`)

	reBareUpperM = regexp.MustCompile(`^\d+(?:\.\d+)?\s*M+$`)
	reBareB      = regexp.MustCompile(`^B+$`)

	reClockAtStart = regexp.MustCompile(`^(\d+):(\d{1,2})(?::(\d{1,2}))?(.*)$`)
	reTimePart     = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*((?i:years?|yrs?|months?|mons?|weeks?|wks?|days?|hours?|hrs?|minutes?|mins?|seconds?|secs?|mo|y|w|d|h|s)|m|M)(.*)$`)
)

func normalizeCommon(text string) string {
	return strings.TrimSpace(commonReplacer.Replace(text))
}

func normalizeUnits(text string) string {
	return strings.TrimSpace(arabicUnitReplacer.Replace(normalizeCommon(text)))
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isAllCaps(s string) bool {
	hasUpper := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			return false
		}
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
		}
	}
	return hasUpper
}

func isBareUpperM(s string) bool {
	return reBareUpperM.MatchString(strings.TrimSpace(s))
}

func unitMultiplier(base int64, unit string) (int64, bool) {
	b := normalizeBase(base)
	u := strings.ToUpper(strings.TrimSpace(unit))
	if u == "" {
		return 0, false
	}
	switch u[0] {
	case 'B':
		return 1, true
	case 'K':
		return b, true
	case 'M':
		return b * b, true
	case 'G':
		return b * b * b, true
	case 'T':
		return b * b * b * b, true
	case 'P':
		return b * b * b * b * b, true
	default:
		return 0, false
	}
}

func mulBytes(num float64, mult int64) int64 {
	if num <= 0 || math.IsNaN(num) || math.IsInf(num, 0) || mult <= 0 {
		return 0
	}
	v := math.Round(num * float64(mult))
	if v >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	if v <= 0 {
		return 0
	}
	return int64(v)
}

func cleanNumberFormat(text string) string {
	// إزالة المسافات بين الأرقام مثل "1 234 567" دون المساس بالمسافة قبل الوحدة.
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == ' ' && i > 0 && i+1 < len(text) && isDigit(text[i-1]) && isDigit(text[i+1]) {
			continue
		}
		b.WriteByte(text[i])
	}
	s := b.String()

	if strings.Contains(s, ".") {
		return strings.ReplaceAll(s, ",", "")
	}
	if strings.Count(s, ",") == 1 {
		idx := strings.IndexByte(s, ',')
		digitsAfter := 0
		for j := idx + 1; j < len(s) && isDigit(s[j]); j++ {
			digitsAfter++
		}
		// إذا كانت الفاصلة متبوعة برقم أو رقمين فقط فهي كسر عشري (1,5 GiB)، وإلا فاصلة آلاف (1,500 KiB).
		if digitsAfter == 1 || digitsAfter == 2 {
			return s[:idx] + "." + s[idx+1:]
		}
	}
	return strings.ReplaceAll(s, ",", "")
}

// ---------------------------------------------------------------------------
// تحليل اسم البروفايل بأي صيغة (البيانات والوقت بأي ترتيب أو التصاق)
// ---------------------------------------------------------------------------

func parsePlan(name string, base int64) (dataLimit int64, dataUnlimited bool, timeLimit int64, timeUnlimited bool) {
	b := normalizeBase(base)
	cleaned := normalizeUnits(name)
	if cleaned == "" {
		return 0, false, 0, false
	}

	segments := strings.FieldsFunc(cleaned, isSegmentSeparator)
	var deferredUpperM []string

	for _, rawSeg := range segments {
		seg := strings.TrimSpace(rawSeg)
		if seg == "" {
			continue
		}

		if isUnlimited(seg) {
			if dataLimit == 0 && !dataUnlimited {
				dataUnlimited = true
			} else if timeLimit == 0 && !timeUnlimited {
				timeUnlimited = true
			}
			continue
		}

		// الأولوية لتمييز المدد الزمنية الكاملة حتى لا يُلتقط "30m" أو "2m" داخلها كبيانات.
		if span, ok := parseTimeExpr(seg, false); ok && span > 0 {
			if timeLimit == 0 && !timeUnlimited {
				timeLimit = span
			}
			continue
		}

		rest := seg
		if size, matchedStr, ok := extractDataToken(rest, b); ok && size > 0 {
			if dataLimit == 0 && !dataUnlimited {
				dataLimit = size
			} else if isBareUpperM(matchedStr) {
				deferredUpperM = append(deferredUpperM, strings.TrimSpace(matchedStr))
			}
			rest = strings.TrimSpace(strings.Replace(rest, matchedStr, " ", 1))
		}

		if rest == "" {
			continue
		}

		if timeLimit == 0 && !timeUnlimited {
			if span, ok := parseTimeExpr(rest, false); ok && span > 0 {
				timeLimit = span
				continue
			}
		}

		// معالجة المقاطع المفصولة بمسافات مثل "1000 30 GB 3w 2d 30h 2m 1s" أو "1000 un 8h".
		var timeAcc int64
		inTimeRun := false
		for _, sub := range strings.Fields(rest) {
			if isUnlimited(sub) {
				if dataLimit == 0 && !dataUnlimited {
					dataUnlimited = true
				} else if timeLimit == 0 && !timeUnlimited {
					timeUnlimited = true
				}
				continue
			}
			if isBareUpperM(sub) {
				deferredUpperM = append(deferredUpperM, sub)
				continue
			}
			if timeLimit == 0 && !timeUnlimited {
				if span, ok := parseTimeExpr(sub, false); ok && span > 0 {
					timeAcc += span
					inTimeRun = true
					continue
				}
				if inTimeRun {
					break
				}
			}
		}
		if timeLimit == 0 && !timeUnlimited && timeAcc > 0 {
			timeLimit = timeAcc
		}
	}

	// إذا تم تحديد البيانات بالفعل وبقيت قيمة مثل "30M" (كبيرة)، تُفسَّر كدقائق للوقت.
	if timeLimit == 0 && !timeUnlimited && (dataLimit > 0 || dataUnlimited) {
		for _, tok := range deferredUpperM {
			if span, ok := parseTimeExpr(tok, true); ok && span > 0 {
				timeLimit = span
				break
			}
		}
	}

	return dataLimit, dataUnlimited, timeLimit, timeUnlimited
}

func isSegmentSeparator(r rune) bool {
	switch r {
	case '-', '_', '/', ',', '|', ';', '(', ')', '[', ']', '•', '·', '–', '—':
		return true
	}
	return false
}

func extractDataToken(token string, base int64) (int64, string, bool) {
	matches := reDataInPlan.FindAllStringSubmatchIndex(token, -1)
	for _, loc := range matches {
		full := token[loc[0]:loc[1]]
		numStr := token[loc[2]:loc[3]]
		unitStr := token[loc[4]:loc[5]]
		end := loc[1]

		// منع التقاط كلمات مثل "30Min" أو "30Mon" أو "30Bit" كوحدات بيانات.
		if end < len(token) && isASCIILetter(token[end]) {
			if isBareUpperM(full) || reBareB.MatchString(unitStr) {
				continue
			}
		}

		num, err := strconv.ParseFloat(numStr, 64)
		if err != nil || num <= 0 {
			continue
		}
		mult, ok := unitMultiplier(base, unitStr)
		if !ok {
			continue
		}
		return mulBytes(num, mult), full, true
	}
	return 0, "", false
}

// ---------------------------------------------------------------------------
// أدوات التحويل والتنسيق
// ---------------------------------------------------------------------------

// parseSize يحوّل أي صيغة حجم بيانات ("123.4 MiB", "1.5G", "500 MB", "1,234.5 MiB", "123456") إلى بايت.
func parseSize(text string, base int64) int64 {
	b := normalizeBase(base)
	s := cleanNumberFormat(normalizeUnits(text))
	if s == "" {
		return 0
	}
	if m := reSizeToken.FindStringSubmatch(s); len(m) == 3 {
		if num, err := strconv.ParseFloat(m[1], 64); err == nil {
			if mult, ok := unitMultiplier(b, m[2]); ok {
				return mulBytes(num, mult)
			}
		}
	}
	if num, err := strconv.ParseFloat(s, 64); err == nil && num > 0 {
		return mulBytes(num, 1)
	}
	return 0
}

// parseSpan يحوّل أي صيغة مدة زمنية ("3w2d30h2m1s", "3w2d04:15:30", "08:30:00", "2h 30m", "3600") إلى ثوانٍ.
func parseSpan(text string) int64 {
	s := normalizeUnits(text)
	if s == "" {
		return 0
	}
	if span, ok := parseTimeExpr(s, true); ok {
		return span
	}
	if num, err := strconv.ParseFloat(cleanNumberFormat(s), 64); err == nil && num > 0 {
		return int64(math.Round(num))
	}
	return 0
}

// parseTimeExpr يحلل السلسلة الزمنية بالكامل بدقة، ويدعم الوحدات w/d/h/m/s/mo/y والساعة HH:MM:SS.
func parseTimeExpr(text string, allowBareUpperM bool) (int64, bool) {
	s := strings.TrimSpace(text)
	if s == "" {
		return 0, false
	}

	rest := s
	var totalFloat float64
	matched := false
	strongUnits := 0
	sawUpperM := false
	var upperMVals []float64

	for {
		rest = strings.TrimSpace(rest)
		if rest == "" {
			break
		}

		if m := reClockAtStart.FindStringSubmatch(rest); len(m) == 5 {
			p1, err1 := strconv.ParseInt(m[1], 10, 64)
			p2, err2 := strconv.ParseInt(m[2], 10, 64)
			if err1 != nil || err2 != nil {
				return 0, false
			}
			if m[3] != "" {
				p3, err3 := strconv.ParseInt(m[3], 10, 64)
				if err3 != nil || p2 >= 60 || p3 >= 60 {
					return 0, false
				}
				totalFloat += float64(p1*3600 + p2*60 + p3)
			} else {
				if p2 >= 60 {
					return 0, false
				}
				totalFloat += float64(p1*60 + p2)
			}
			strongUnits++
			matched = true
			rest = m[4]
			continue
		}

		if m := reTimePart.FindStringSubmatch(rest); len(m) == 4 {
			val, err := strconv.ParseFloat(m[1], 64)
			if err != nil || val < 0 {
				return 0, false
			}
			rawUnit := m[2]
			switch strings.ToLower(rawUnit) {
			case "y", "yr", "yrs", "year", "years":
				totalFloat += val * 365 * 86400
				strongUnits++
			case "mo", "mon", "mons", "month", "months":
				totalFloat += val * 30 * 86400
				strongUnits++
			case "w", "wk", "wks", "week", "weeks":
				totalFloat += val * 604800
				strongUnits++
			case "d", "day", "days":
				totalFloat += val * 86400
				strongUnits++
			case "h", "hr", "hrs", "hour", "hours":
				totalFloat += val * 3600
				strongUnits++
			case "min", "mins", "minute", "minutes":
				totalFloat += val * 60
			case "m":
				if rawUnit == "M" {
					sawUpperM = true
					upperMVals = append(upperMVals, val)
				}
				totalFloat += val * 60
			case "s", "sec", "secs", "second", "seconds":
				totalFloat += val
				strongUnits++
			default:
				return 0, false
			}
			matched = true
			rest = m[3]
			continue
		}

		return 0, false
	}

	if !matched {
		return 0, false
	}

	if sawUpperM && !allowBareUpperM {
		allLess60 := true
		for _, v := range upperMVals {
			if v >= 60 {
				allLess60 = false
				break
			}
		}
		if !(isAllCaps(s) && strongUnits >= 2 && allLess60) {
			return 0, false
		}
	}

	total := int64(math.Round(totalFloat))
	if total < 0 {
		return 0, false
	}
	return total, true
}

// parseValidity يقرأ expAfter بأي صيغة: مدة متبقية أو ثوانٍ أو تاريخ انتهاء (بما في ذلك صيغة RouterOS).
func parseValidity(text string) (int64, bool) {
	s := normalizeUnits(text)
	lower := strings.ToLower(s)
	switch lower {
	case "", "...", "null", "none", "n/a":
		return 0, false
	case "-", "0", "0s", "0m", "00:00:00":
		return 0, true
	}

	if span, ok := parseTimeExpr(s, true); ok {
		return span, true
	}

	if num, err := strconv.ParseFloat(cleanNumberFormat(s), 64); err == nil && num >= 0 {
		return int64(math.Round(num)), true
	}

	dateCandidate := s
	if len(dateCandidate) >= 4 && dateCandidate[3] == '/' && isASCIILetter(dateCandidate[0]) {
		dateCandidate = strings.ToUpper(dateCandidate[:1]) + strings.ToLower(dateCandidate[1:3]) + dateCandidate[3:]
	}

	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04",
		"2006-01-02",
		"Jan/02/2006 15:04:05",
		"Jan/2/2006 15:04:05",
		"Jan/02/2006",
		"02/01/2006 15:04:05",
		"02-01-2006 15:04:05",
		"2006/01/02 15:04:05",
	}
	for _, layout := range layouts {
		if end, err := time.ParseInLocation(layout, dateCandidate, time.Local); err == nil {
			seconds := int64(time.Until(end).Seconds())
			if seconds < 0 {
				seconds = 0
			}
			return seconds, true
		}
	}
	return 0, false
}

func formatBytes(bytes int64, base int64) string {
	b := normalizeBase(base)
	if bytes <= 0 {
		return "0 B"
	}
	kb := b
	mb := kb * b
	gb := mb * b
	tb := gb * b
	pb := tb * b
	switch {
	case bytes >= pb:
		return formatUnit(float64(bytes)/float64(pb), "PB", 2)
	case bytes >= tb:
		return formatUnit(float64(bytes)/float64(tb), "TB", 2)
	case bytes >= gb:
		return formatUnit(float64(bytes)/float64(gb), "GB", 2)
	case bytes >= mb:
		return formatUnit(float64(bytes)/float64(mb), "MB", 0)
	case bytes >= kb:
		return formatUnit(float64(bytes)/float64(kb), "KB", 0)
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

func formatRemainingBytes(left, total, base int64) string {
	if left <= 0 {
		return "0 B"
	}
	b := normalizeBase(base)
	leftStr := formatBytes(left, b)
	totalStr := formatBytes(total, b)
	if left < total && leftStr == totalStr {
		kb := b
		mb := kb * b
		gb := mb * b
		tb := gb * b
		switch {
		case left >= tb:
			return formatUnit(float64(left)/float64(tb), "TB", 4)
		case left >= gb:
			return formatUnit(float64(left)/float64(gb), "GB", 4)
		case left >= mb:
			return formatUnit(float64(left)/float64(mb), "MB", 2)
		case left >= kb:
			return formatUnit(float64(left)/float64(kb), "KB", 2)
		}
	}
	return leftStr
}

func formatUnit(value float64, unit string, decimals int) string {
	text := strconv.FormatFloat(value, 'f', decimals, 64)
	if decimals > 0 {
		text = strings.TrimRight(text, "0")
		text = strings.TrimRight(text, ".")
	}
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
	if minutes > 0 {
		parts = append(parts, fmt.Sprintf("%dm", minutes))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("%ds", seconds)
	}
	return strings.Join(parts, " ")
}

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
	s := strings.ToUpper(normalizeUnits(token))
	switch s {
	case "UN", "UNL", "UNLTD", "UNLIMITED", "INF", "INFINITE", "NEVER":
		return true
	}
	return false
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
