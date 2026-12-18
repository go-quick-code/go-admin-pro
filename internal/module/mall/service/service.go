// Package service 是 mall 模块的业务层（issue #174-#182，docs/mall-mvp-spec.md
// §1/§2/§3/§4/§7）。
//
// 规则来源：docs/mall-mvp-spec.md §1–§4/§6/§7；tracker issue #174（骨架+会员）/
// #175（积分）/#176（商品基础主数据：分类/品牌/属性）/#177（SPU/SKU）/
// #178（C 端身份与商品浏览）/ #179（购物车/下单/编号）/ #180（交易管理端）/
// #181（支付联动）/ #182（超时关单 job）；管理列表 Excel 导出为 PR #184 审查补票。
//
// 域覆盖：
//   - 会员（member_user）：管理端 CRUD + 停启用；mobile 租户内唯一（撞键
//     409）；密码 bcrypt 散列（照 system_user），明文不落库不回传；会员无
//     删除端点（停启用覆盖生命周期，业务数据——积分流水/订单——随会员
//     存续）。C 端注册/登录/我的信息在当前公开端点固定落默认租户
//     （tenant.DefaultID，已接受边界，spec §7 裁决 10）。
//   - 等级（member_level）：CRUD，name/level 双租户内唯一（撞键 409）；
//     删除守卫「被会员引用禁删」（409）。等级纯手工维护（MVP 无经验值体系）。
//   - 地址（member_address）：管理端按会员只读查询；C 端自助 CRUD/默认地址
//     维护见 member_app.go。
//   - 积分（member_point_config/record，#175）：member_user.point_balance
//     只经唯一入账入口（point.go ApplyPointChange，照 pay wallet 先例）变动，
//     任何其它路径不得直改；配置租户级单行惰性 upsert；流水 append-only。
//   - 商品主数据（product_category/brand/property/property_value，#176）：
//     分类两级树（叶子才可挂 SPU）、品牌/属性值唯一、删除守卫；C 端只可见
//     上架 SPU（product_app.go）。
//   - SPU/SKU（product_spu/product_sku，#177/#191）：单/多规格、稳定 SKU ID
//     增量保存（全不带 ID 走旧式全量替换）、规格名快照服务端写定、上下架是
//     购买边界、有订单引用不可删。
//   - 交易（trade_cart/trade_order/trade_order_item，#179/#180）：购物车合并
//     数量、下单即扣库存（行锁条件 UPDATE）+ 成交快照 + SO 编号、取消/关单
//     回补、超时关单 job（#182）；订单状态机纯函数校验。
//   - 支付联动（#181）：mall 单向依赖 pay service，C 端支付经 mall 端点内部
//     转 pay；支付成功经 OrderSuccessHandler 同事务置单已支付并积分入账。
//   - 导出（export.go）：会员/SPU/交易订单三管理列表 Excel，复用列表筛选与
//     租户隔离口径。
//
// 分层形状对照 pay：dto 收请求、repository 收查询、service 收规则与事务、
// api 收 HTTP；字段级校验纯函数见 member_rules.go / point_rules.go /
// product_rules.go / product_spu_rules.go / trade_rules.go（外部测试包测试）。
package service

import (
	"context"
	"time"

	mallrepo "github.com/go-quick-code/go-admin-pro/internal/module/mall/repository"
	payservice "github.com/go-quick-code/go-admin-pro/internal/module/pay/service"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/authn"
)

// Service 汇聚 mall 模块的业务能力。
type Service struct {
	repo *mallrepo.Repository
	// location 是业务时区（ADR 0006），由 app 装配时 SetLocation 注入：
	// SO 单号日期键一律按它划分（trade.go businessNow）。nil 时退回 time.Local。
	location *time.Location
	// memberTokenSecret/memberTokenTTL 是 C 端会员令牌（issue #178，T5）的
	// 签名材料：app 装配期经 SetMemberTokenAuth 注入（config mall.jwt-secret /
	// mall.token-ttl）。密钥缺失在 app.New 装配首检 fail-closed 拒启；
	// 签发/校验侧再防御（见 member_token.go memberTokenReady）。
	memberTokenSecret []byte
	memberTokenTTL    time.Duration
	// paySvc 是 pay Service（issue #181，T8 支付联动）：mall 是 pay 的业务
	// 消费方（mall→pay 单向，spec §2），app 装配期经 SetPaySvc 注入——
	// C 端发起支付的建单/转发起（trade_pay.go AppPayOrder）；支付成功联动
	// 由 app 装配期 paySvc.SetOrderSuccessHandler(mallSvc.HandlePaySuccess)
	// 反向注册（pay 对 mall 零依赖，只持函数值）。未注入时支付端点 500
	//（paySvcReady 防御，fail-closed）。
	paySvc *payservice.Service
	// tenants 是启用租户清单来源（issue #182，T9 超时关单 job 的跨租户迭代
	// 数据源）：app 装配期经 SetTenantLister 注入（system Service 直接满足
	// TenantLister 窄接口，照 pay 同型）。未注入时 job 报错拒跑（fail-closed）。
	tenants TenantLister
}

// New 创建 mall Service。
func New(repo *mallrepo.Repository) *Service {
	return &Service{repo: repo}
}

// mallTenantID 取当前请求主体的租户 ID（入账原语走显式租户参数裸 SQL 的
// 租户来源，照 payTenantID 先例）：无登录主体返回 0，调用方 fail-closed。
func mallTenantID(ctx context.Context) int64 {
	if p, ok := authn.From(ctx); ok {
		return p.TenantID
	}
	return 0
}
