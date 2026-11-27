package platform

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
)

type (
	actorKey     struct{}
	actorRoleKey struct{}
)

// WithActor 让请求链把已认证用户名带进 SQL/事件层，写流水与发布事件时保留操作者快照。
func WithActor(ctx context.Context, username string) context.Context {
	return context.WithValue(ctx, actorKey{}, username)
}

// OperationActor 返回当前操作用户名；后台任务或测试未注入时返回空串。
func OperationActor(ctx context.Context) string {
	name, _ := ctx.Value(actorKey{}).(string)
	return name
}

// WithActorRole 让请求链把已认证角色带进业务与结账鉴权层。
func WithActorRole(ctx context.Context, role string) context.Context {
	return context.WithValue(ctx, actorRoleKey{}, role)
}

// ActorRole 返回当前操作角色；后台任务或未注入时返回空串。
func ActorRole(ctx context.Context) string {
	role, _ := ctx.Value(actorRoleKey{}).(string)
	return role
}

// 流水类型，和记录页筛选项一一对应。
const (
	OpPurchase       = "purchase"
	OpTap            = "tap"
	OpUntap          = "untap"
	OpManualSale     = "manual_sale"
	OpSaleVoid       = "sale_void"
	OpStock          = "stock"
	OpRetailOn       = "retail_on"
	OpRetailOff      = "retail_off"
	OpScreenOn       = "screen_on"
	OpScreenOff      = "screen_off"
	OpMemberCreate   = "member_create"
	OpMemberRecharge = "member_recharge"
	OpMemberAdjust   = "member_adjust"
	OpPassIssue      = "pass_issue"
	OpPassRevoke     = "pass_revoke"
	OpDiscount       = "discount"
	OpFreeFlowStart  = "free_flow_start"
	OpFreeFlowPour   = "free_flow_pour"
	OpFreeFlowEnd    = "free_flow_end"
)

// LogOperation 在业务事务里写入一条营运流水：业务回滚，流水同步回滚。
func LogOperation(ctx context.Context, tx pgx.Tx, kind, subject, detail string) error {
	_, err := tx.Exec(ctx, `insert into operation_events (kind, subject, detail, actor) values ($1,$2,$3,$4)`,
		kind, strings.TrimSpace(subject), strings.TrimSpace(detail), OperationActor(ctx))
	return err
}

func BeerSubject(brewery, name string) string {
	if strings.TrimSpace(brewery) == "" {
		return name
	}
	return brewery + " · " + name
}

func RetailSubject(name string) string { return "零售 · " + name }

func MemberSubject(name, phone string) string {
	n := strings.TrimSpace(name)
	p := strings.TrimSpace(phone)
	if n == "" {
		return "会员 · " + p
	}
	if p == "" {
		return "会员 · " + n
	}
	return "会员 · " + n + " (" + p + ")"
}

// MemberEventSubject 用于外发 Webhook 主题，脱敏掉完整手机号避免群通知泄密。
func MemberEventSubject(name string) string {
	n := strings.TrimSpace(name)
	if n == "" {
		return "会员"
	}
	return "会员 · " + n
}

// MaskPhone 对手机号做中段脱敏（如 138****8000），供收银台对普通店员展示。
func MaskPhone(phone string) string {
	s := strings.TrimSpace(phone)
	if s == "" {
		return ""
	}
	if len(s) >= 7 {
		return s[:3] + "****" + s[len(s)-4:]
	}
	if len(s) >= 5 {
		return s[:2] + "**" + s[len(s)-2:]
	}
	return "****"
}

// EscapeLike 转义 PostgreSQL LIKE/ILIKE 模式串中的通配符，配合 ESCAPE '\' 使用。
func EscapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
