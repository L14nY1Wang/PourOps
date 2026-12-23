package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"pourops/internal/platform"
	"pourops/internal/testutil"
	"pourops/internal/ui"
	"pourops/migrations"
	"pourops/web"
)

func TestWantsJSONResponseAndGuard401(t *testing.T) {
	cases := []struct {
		accept string
		want   bool
	}{
		{"", false},
		{"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8", false},
		{"application/json", true},
		{"application/json, text/plain, */*", true},
		{"text/html, application/json;q=0.9", false},
		{"text/html, application/json", false},
		{"application/json, text/html;q=0.8", true},
		{"application/json;q=0", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/admin/beers/lookup", nil)
		if tc.accept != "" {
			req.Header.Set("Accept", tc.accept)
		}
		if got := wantsJSONResponse(req); got != tc.want {
			t.Errorf("wantsJSONResponse(%q) = %v, want %v", tc.accept, got, tc.want)
		}
	}

	svc := NewService(nil, []byte("test-secret"), nil)
	for _, guard := range []struct {
		name string
		wrap func(http.HandlerFunc) http.HandlerFunc
	}{
		{"RequireAuth", svc.RequireAuth},
		{"RequireAny", svc.RequireAny},
	} {
		h := guard.wrap(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})

		reqJSON := httptest.NewRequest(http.MethodGet, "/api/test", nil)
		reqJSON.Header.Set("Accept", "application/json")
		recJSON := httptest.NewRecorder()
		h(recJSON, reqJSON)
		if recJSON.Code != http.StatusUnauthorized {
			t.Fatalf("%s JSON unauth status = %d, want 401", guard.name, recJSON.Code)
		}
		var payload map[string]string
		if err := json.Unmarshal(recJSON.Body.Bytes(), &payload); err != nil || payload["error"] != "登录已过期" {
			t.Fatalf("%s JSON unauth body = %q (err=%v)", guard.name, recJSON.Body.String(), err)
		}
		if recJSON.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s JSON unauth missing no-store", guard.name)
		}

		reqHTML := httptest.NewRequest(http.MethodGet, "/admin/", nil)
		reqHTML.Header.Set("Accept", "text/html,application/json;q=0.5")
		recHTML := httptest.NewRecorder()
		h(recHTML, reqHTML)
		if recHTML.Code != http.StatusSeeOther || recHTML.Header().Get("Location") != "/admin/login" {
			t.Fatalf("%s HTML unauth = %d loc=%q", guard.name, recHTML.Code, recHTML.Header().Get("Location"))
		}
	}
}

func TestValidateTwoFactorStartupNoPoolAndBadKey(t *testing.T) {
	t.Setenv(twoFactorKeyEnv, "")
	if err := ValidateTwoFactorStartup(context.Background(), nil); err != nil {
		t.Fatalf("empty key with nil pool should pass, got %v", err)
	}
	t.Setenv(twoFactorKeyEnv, "not-valid-hex")
	if err := ValidateTwoFactorStartup(context.Background(), nil); err == nil {
		t.Fatal("malformed TWO_FACTOR_KEY should fail fast at startup")
	}
	t.Setenv(twoFactorKeyEnv, strings.Repeat("ab", 32))
	if err := ValidateTwoFactorStartup(context.Background(), nil); err != nil {
		t.Fatalf("valid key should pass, got %v", err)
	}
}

func TestLoginThrottleSingleIPDoesNotLockOutGlobalBoss(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := context.Background()
	if _, err := SaveUser(ctx, pool, User{Username: "boss", Role: RoleBoss, Active: true}, "boss-pass-ok"); err != nil {
		t.Fatalf("SaveUser: %v", err)
	}
	svc := login2FAServer(pool)

	// 单个攻击者 IP 对 boss 连续发 15 次错误密码：第 9 次起被 (IP, username) 拦截返回 429，不计入全局 distAcctLimiter。
	for i := range 15 {
		rec := httptest.NewRecorder()
		svc.Login(rec, login2FAPost("/admin/login", url.Values{"username": {"boss"}, "password": {"wrong-pass"}}, "198.51.100.9"))
		if i >= 8 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("attacker iter %d: status=%d, want 429", i, rec.Code)
		}
	}

	// 真实 BOSS 从另一 IP 登录必须不受单 IP 攻击者影响。
	recOK := httptest.NewRecorder()
	svc.Login(recOK, login2FAPost("/admin/login", url.Values{"username": {"boss"}, "password": {"boss-pass-ok"}}, "203.0.113.50"))
	if recOK.Code != http.StatusSeeOther || login2FACookie(recOK, SessionCookie) == nil {
		t.Fatalf("legitimate boss login blocked by single-IP DoS: code=%d body=%s", recOK.Code, recOK.Body.String())
	}

	// 伪造大量未知用户名不得挤出已认证账号桶（acctLimiter）。
	svc.acctLimiter.recordFailure("id:42")
	for i := range 5000 {
		svc.distAcctLimiter.recordFailure("u:bogus-" + strconv.Itoa(i))
	}
	if svc.acctLimiter.hits["id:42"] == nil {
		t.Fatal("bogus usernames evicted authenticated acctLimiter entry")
	}
}

func TestPasswordRuneLengthRejectsTwoCJKChars(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := context.Background()

	// "密码" 为 6 字节但仅 2 个字符，必须被 SaveUser 与 SeedBoss 拒绝。
	if _, err := SaveUser(ctx, pool, User{Username: "cjkshort", Role: RoleStaff, Active: true}, "密码"); err == nil {
		t.Fatal("2 个汉字（6 字节）不应通过至少 6 位密码校验")
	}
	t.Setenv("BOSS_PASSWORD", "密码")
	if err := SeedBoss(ctx, pool); err == nil {
		t.Fatal("SeedBoss 不应接受 2 个汉字密码")
	}
	// 6 个汉字应通过。
	if _, err := SaveUser(ctx, pool, User{Username: "cjkok", Role: RoleStaff, Active: true}, "秘密口令一二"); err != nil {
		t.Fatalf("6 个汉字密码应允许，实际报错: %v", err)
	}
}

func TestBossSelfBypassBlockedLastBossProtectedAndAuditLogged(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := context.Background()
	renderer := ui.MustRenderer(web.TemplatesFS, nil, func() string { return "PourOps" })
	svc := NewService(pool, []byte("test-secret"), renderer)
	mux := http.NewServeMux()
	svc.RegisterRoutes(mux)

	boss, _ := login2FAEnable(t, pool, "boss_self", "boss-pass-1", RoleBoss)
	bossCookie := &http.Cookie{
		Name:  SessionCookie,
		Value: svc.SignSession(boss.ID, boss.AuthVersion, time.Now().Add(time.Hour)),
	}

	// 1. BOSS 禁止通过 /admin/users/{own_id}/reset-2fa 绕过自身 2FA 验证。
	reqResetSelf := httptest.NewRequest(http.MethodPost, "http://bar.local/admin/users/"+strconv.FormatInt(boss.ID, 10)+"/reset-2fa", nil)
	reqResetSelf.AddCookie(bossCookie)
	recResetSelf := httptest.NewRecorder()
	mux.ServeHTTP(recResetSelf, reqResetSelf)
	_, errMsg := platform.ReadFlashCookies(recResetSelf.Result().Cookies())
	if recResetSelf.Code != http.StatusSeeOther || !strings.Contains(errMsg, "账号安全") {
		t.Fatalf("self reset-2fa should be blocked with flash guidance, got code=%d err=%q", recResetSelf.Code, errMsg)
	}
	afterBoss, err := GetUser(ctx, pool, boss.ID)
	if err != nil || !afterBoss.TwoFactor {
		t.Fatalf("boss 2FA should still be enabled after blocked self reset: %+v err=%v", afterBoss, err)
	}

	// 2. BOSS 禁止通过 /admin/users (UserSave) 直接覆写自身密码。
	formSelfPW := url.Values{
		"id":       {strconv.FormatInt(boss.ID, 10)},
		"username": {boss.Username},
		"role":     {RoleBoss},
		"active":   {"1"},
		"password": {"new-hijack-pass"},
	}
	reqSelfPW := httptest.NewRequest(http.MethodPost, "http://bar.local/admin/users", strings.NewReader(formSelfPW.Encode()))
	reqSelfPW.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqSelfPW.AddCookie(bossCookie)
	recSelfPW := httptest.NewRecorder()
	mux.ServeHTTP(recSelfPW, reqSelfPW)
	if recSelfPW.Code != http.StatusBadRequest || !strings.Contains(recSelfPW.Body.String(), "账号安全") {
		t.Fatalf("self password overwrite via UserSave should return 400, got %d", recSelfPW.Code)
	}
	afterBoss, _ = GetUser(ctx, pool, boss.ID)
	if !CheckPassword("boss-pass-1", afterBoss.PasswordHash) {
		t.Fatal("blocked self password overwrite mutated password hash")
	}

	// 3. 最后 BOSS 保护：仅剩 1 个启用 BOSS 时，降权/停用/删除均被拒绝。
	if _, err := SaveUser(ctx, pool, User{ID: boss.ID, Username: boss.Username, Role: RoleManager, Active: true}, ""); err == nil {
		t.Fatal("降权最后一个启用 BOSS 应被拒绝")
	}
	if err := ToggleUser(ctx, pool, boss.ID); err == nil {
		t.Fatal("停用最后一个启用 BOSS 应被拒绝")
	}
	if err := DeleteUser(ctx, pool, boss.ID); err == nil {
		t.Fatal("删除最后一个启用 BOSS 应被拒绝")
	}

	// 并发 2 个 BOSS 互相删除，事务内 FOR UPDATE 必须保证至少存活 1 个启用 BOSS。
	boss2ID, err := SaveUser(ctx, pool, User{Username: "boss_two", Role: RoleBoss, Active: true}, "boss-pass-2")
	if err != nil {
		t.Fatalf("SaveUser boss2: %v", err)
	}
	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, targetID := range []int64{boss.ID, boss2ID} {
		wg.Add(1)
		go func(tid int64) {
			defer wg.Done()
			<-start
			errCh <- DeleteUser(ctx, pool, tid)
		}(targetID)
	}
	close(start)
	wg.Wait()
	close(errCh)
	var okCount, errCount int
	for e := range errCh {
		if e == nil {
			okCount++
		} else {
			errCount++
		}
	}
	if okCount != 1 || errCount != 1 {
		t.Fatalf("concurrent dual-boss delete should allow exactly 1 and block 1; ok=%d err=%d", okCount, errCount)
	}
	var remainingBoss int
	if err := pool.QueryRow(ctx, `select count(*)::int from users where role='boss' and active`).Scan(&remainingBoss); err != nil || remainingBoss != 1 {
		t.Fatalf("expected 1 active boss remaining, got %d (err=%v)", remainingBoss, err)
	}

	// 4. 验证安全操作已记录到 operation_events(kind='auth_security')。
	var auditCnt int
	if err := pool.QueryRow(ctx, `select count(*)::int from operation_events where kind=$1`, opAuthSecurity).Scan(&auditCnt); err != nil || auditCnt < 2 {
		t.Fatalf("expected auth_security audit events >= 2, got %d (err=%v)", auditCnt, err)
	}

	// 5. 启动期 ValidateTwoFactorStartup 校验。
	t.Setenv(twoFactorKeyEnv, "")
	if remainingBoss == 1 {
		var has2FA int
		_ = pool.QueryRow(ctx, `select count(*)::int from users where totp_secret <> ''`).Scan(&has2FA)
		if has2FA > 0 {
			if err := ValidateTwoFactorStartup(ctx, pool); err == nil {
				t.Fatal("有 2FA 用户但缺 TWO_FACTOR_KEY 时 ValidateTwoFactorStartup 必须报错")
			}
			t.Setenv(twoFactorKeyEnv, strings.Repeat("ab", 32))
			if err := ValidateTwoFactorStartup(ctx, pool); err != nil {
				t.Fatalf("配置合法 TWO_FACTOR_KEY 时 ValidateTwoFactorStartup 应通过: %v", err)
			}
		}
	}
}

func TestAccountSecurityLevel4LockoutClearsSession(t *testing.T) {
	pool := testutil.NewTestPool(t, migrations.FS)
	ctx := context.Background()
	renderer := ui.MustRenderer(web.TemplatesFS, nil, func() string { return "PourOps" })
	svc := NewService(pool, []byte("test-secret"), renderer)
	mux := http.NewServeMux()
	svc.RegisterRoutes(mux)

	u, _ := login2FAEnable(t, pool, "sec_lock4", "pass-1234", RoleManager)
	// 预置为 level=3 且已有 4 次失败，下一次错误动态码将触发 level=4 并递增 auth_version。
	if _, err := pool.Exec(ctx, `update users set otp_lock_level=3, otp_failures=4, otp_blocked_until=null where id=$1`, u.ID); err != nil {
		t.Fatal(err)
	}
	sess := &http.Cookie{
		Name:  SessionCookie,
		Value: svc.SignSession(u.ID, u.AuthVersion, time.Now().Add(time.Hour)),
	}
	form := url.Values{
		"current_password": {"pass-1234"},
		"new_password":     {"new-pass-5678"},
		"confirm_password": {"new-pass-5678"},
		"code":             {"000000"},
	}
	req := httptest.NewRequest(http.MethodPost, "http://bar.local/account/security/password", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sess)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/login" {
		t.Fatalf("level-4 lockout during password change should redirect to /admin/login, got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == SessionCookie && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("level-4 lockout must clear SessionCookie")
	}
}
