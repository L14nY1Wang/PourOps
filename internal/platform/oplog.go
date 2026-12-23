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
	OpPurchase        = "purchase"
	OpTap             = "tap"
	OpUntap           = "untap"
	OpManualSale      = "manual_sale"
	OpSaleVoid        = "sale_void"
	OpStock           = "stock"
	OpRetailOn        = "retail_on"
	OpRetailOff       = "retail_off"
	OpScreenOn        = "screen_on"
	OpScreenOff       = "screen_off"
	OpMemberCreate    = "member_create"
	OpMemberRecharge  = "member_recharge"
	OpMemberAdjust    = "member_adjust"
	OpPassIssue       = "pass_issue"
	OpPassRevoke      = "pass_revoke"
	OpDiscount        = "discount"
	OpFreeFlowStart   = "free_flow_start"
	OpFreeFlowPour    = "free_flow_pour"
	OpFreeFlowEnd     = "free_flow_end"
	OpPaymentRefund   = "payment_refund"
	OpKegAdjust       = "keg_adjust"
	OpSettingsUpdate  = "settings_update"
	OpMemberUpdate    = "member_update"
	OpDiscountRule    = "discount_rule"
	OpPassPlan        = "pass_plan"
	OpTierUpdate      = "tier_update"
	OpOrderBindMember = "order_bind_member"
	OpAuthSecurity    = "auth_security"
)

// OpKindOptions 提供全部营运流水类型及其标准中文展示名称。
var OpKindOptions = []Option{
	{Value: OpPurchase, Label: "进货"},
	{Value: OpTap, Label: "上架"},
	{Value: OpUntap, Label: "下架"},
	{Value: OpManualSale, Label: "手工售出"},
	{Value: OpSaleVoid, Label: "撤销售出"},
	{Value: OpStock, Label: "库存调整"},
	{Value: OpRetailOn, Label: "零售上架"},
	{Value: OpRetailOff, Label: "零售下架"},
	{Value: OpScreenOn, Label: "酒单上屏"},
	{Value: OpScreenOff, Label: "酒单下屏"},
	{Value: OpMemberCreate, Label: "新增会员"},
	{Value: OpMemberRecharge, Label: "会员充值"},
	{Value: OpMemberAdjust, Label: "会员调账"},
	{Value: OpPassIssue, Label: "办理月卡"},
	{Value: OpPassRevoke, Label: "作废月卡"},
	{Value: OpDiscount, Label: "人工折扣"},
	{Value: OpFreeFlowStart, Label: "开通畅饮"},
	{Value: OpFreeFlowPour, Label: "畅饮出酒"},
	{Value: OpFreeFlowEnd, Label: "结束畅饮"},
	{Value: OpPaymentRefund, Label: "退单退款"},
	{Value: OpKegAdjust, Label: "酒桶成本调整"},
	{Value: OpSettingsUpdate, Label: "系统设置变更"},
	{Value: OpMemberUpdate, Label: "会员资料变更"},
	{Value: OpDiscountRule, Label: "折扣规则变更"},
	{Value: OpPassPlan, Label: "月卡方案变更"},
	{Value: OpTierUpdate, Label: "会员等级变更"},
	{Value: OpOrderBindMember, Label: "账单绑定会员"},
	{Value: OpAuthSecurity, Label: "账号与安全"},
}

// OpKindLabels 将营运流水类型编码映射为中文标签。
var OpKindLabels = func() map[string]string {
	m := make(map[string]string, len(OpKindOptions))
	for _, opt := range OpKindOptions {
		m[opt.Value] = opt.Label
	}
	return m
}()

// OpKindLabel 返回营运流水类型的中文标签，未登记时回退原始值。
func OpKindLabel(kind string) string {
	if label, ok := OpKindLabels[kind]; ok {
		return label
	}
	return kind
}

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

// MaskPhone 对手机号做中段脱敏（如 138****8000），按 rune 切片避免多字节 UTF-8 被截断。
func MaskPhone(phone string) string {
	s := strings.TrimSpace(phone)
	if s == "" {
		return ""
	}
	rs := []rune(s)
	if len(rs) >= 7 {
		return string(rs[:3]) + "****" + string(rs[len(rs)-4:])
	}
	if len(rs) >= 5 {
		return string(rs[:2]) + "**" + string(rs[len(rs)-2:])
	}
	return "****"
}

// EscapeLike 转义 PostgreSQL LIKE/ILIKE 模式串中的通配符，配合 ESCAPE '\' 使用。
func EscapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
