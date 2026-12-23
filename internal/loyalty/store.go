package loyalty

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"pourops/internal/platform"
)

const (
	maxMoneyCents        = 10_000_000 // 单笔/单规则金额上限 ¥100,000，防止极端输入溢出 int32 列
	maxAdjustPoints      = 1_000_000
	maxLoyaltyNoteLen    = 300
	maxAdminSearchLen    = 64
	maxStaffSearchLen    = 40
	defaultSearchResults = 12
)

// NormalizeIdempotencyKey 清理并按 UTF-8 字符边界安全截断幂等键至 <= 128 字节，避免截断多字节字符触发 PG 22021。
func NormalizeIdempotencyKey(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) <= 128 {
		return s
	}
	cut := 0
	for i := range s {
		if i > 128 {
			break
		}
		cut = i
	}
	return s[:cut]
}

func validateLoyaltyNote(raw string) (string, error) {
	note := strings.TrimSpace(raw)
	if utf8.RuneCountInString(note) > maxLoyaltyNoteLen {
		return "", platform.UserErr("备注最多 300 字")
	}
	return note, nil
}

func cleanPhone(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	if s == "" {
		return "", platform.UserErr("手机号不能为空")
	}
	if len(s) < 6 || len(s) > 20 {
		return "", platform.UserErr("手机号长度需在 6 到 20 位之间")
	}
	for i, r := range s {
		if r >= '0' && r <= '9' {
			continue
		}
		if i == 0 && r == '+' {
			continue
		}
		return "", platform.UserErr("手机号只能包含数字或 + 号")
	}
	return s, nil
}

func validateMemberFields(name, phone, memberNo, birthday, note string) (string, string, string, string, string, error) {
	n := strings.TrimSpace(name)
	if n == "" {
		return "", "", "", "", "", platform.UserErr("会员姓名/昵称不能为空")
	}
	if utf8.RuneCountInString(n) > 40 {
		return "", "", "", "", "", platform.UserErr("会员姓名/昵称最多 40 字")
	}
	p, err := cleanPhone(phone)
	if err != nil {
		return "", "", "", "", "", err
	}
	no := strings.TrimSpace(memberNo)
	if utf8.RuneCountInString(no) > 32 {
		return "", "", "", "", "", platform.UserErr("会员卡号过长（最多 32 字）")
	}
	bd := strings.TrimSpace(birthday)
	if utf8.RuneCountInString(bd) > 20 {
		return "", "", "", "", "", platform.UserErr("生日格式过长")
	}
	nt := strings.TrimSpace(note)
	if utf8.RuneCountInString(nt) > maxLoyaltyNoteLen {
		return "", "", "", "", "", platform.UserErr("备注最多 300 字")
	}
	return n, p, no, bd, nt, nil
}

// normalizeRechargePayMethod 严格校验充值/办卡收款方式；空串默认 "qr"，非空非法值明确报错。
func normalizeRechargePayMethod(m string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "", "qr":
		return "qr", nil
	case "cash":
		return "cash", nil
	case "card":
		return "card", nil
	case "other":
		return "other", nil
	case "balance":
		return "balance", nil
	default:
		return "", platform.UserErr("不支持的收款方式")
	}
}

func hasEnoughSearchQuery(q string) bool {
	if q == "" {
		return false
	}
	hasNonASCII := false
	for _, r := range q {
		if r > unicode.MaxASCII {
			hasNonASCII = true
			break
		}
	}
	if hasNonASCII {
		return utf8.RuneCountInString(q) >= 2
	}
	return len(q) >= 4
}

// roundPrincipalDelta 按实充本金在总余额中的比例四舍五入计算本次消耗应扣减的本金金额，
// 避免整数向下截断导致高频小额消费持续虚高剩余本金负债，同时保证扣后 principal <= balance。
func roundPrincipalDelta(principal, balance, spend int) int {
	if principal <= 0 || balance <= 0 || spend <= 0 {
		return 0
	}
	if spend >= balance {
		return principal
	}
	deduct := int((int64(principal)*int64(spend) + int64(balance)/2) / int64(balance))
	if deduct > principal {
		deduct = principal
	}
	if deduct > spend {
		deduct = spend
	}
	minRequired := principal - (balance - spend)
	if deduct < minRequired {
		deduct = minRequired
	}
	return deduct
}
