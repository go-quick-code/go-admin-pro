//go:build integration

// mall 交易域 PR #184 审查修复回归测试（真实 router + MySQL）：
//   - P1 金额试算越界保护（ADR 0007 Money.Mul/Add/Sub）：高价 SKU ×2 结算/下单 400
//     且无订单落库、库存不扣。
package mall_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	malldto "github.com/go-quick-code/go-admin-pro/internal/module/mall/dto"
	mallmodel "github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	mallrepo "github.com/go-quick-code/go-admin-pro/internal/module/mall/repository"
	mallservice "github.com/go-quick-code/go-admin-pro/internal/module/mall/service"
	paymodel "github.com/go-quick-code/go-admin-pro/internal/module/pay/model"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/xerr"
	"github.com/go-quick-code/go-admin-pro/internal/testutil"
)

// TestIntegrationTradeOrderAmountOutOfRange 高价 SKU ×2 越出 decimal(12,2)
// 上限：结算试算与下单均 400 中文「金额」越界文案，订单不落库、库存不扣。
func TestIntegrationTradeOrderAmountOutOfRange(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	spuID, skuID := tradeCreateSaleableSPU(t, env, adminToken, "高价越界商品", "9999999999.99", 5)
	memberID := tradeAdminCreateMember(t, env, adminToken, "13891009001")
	memberToken := tradeMemberToken(t, env, memberID)
	addressID := tradeInsertAddress(t, env, memberID, "高价用户")

	tradeAddCart(t, env, memberToken, skuID, 2)

	// 结算试算：单价 × 2 越界 → 400（文案说清金额越界）。
	status, api := env.Request(t, http.MethodGet, "/mall/app/trade/settlement", memberToken, nil)
	if status != http.StatusBadRequest || !strings.Contains(api.Msg, "金额") {
		t.Fatalf("越界金额试算应 400 且文案点名金额，实际 HTTP %d code %d msg %q",
			status, api.Code, api.Msg)
	}

	// 下单：同样 400，不落订单、不扣库存。
	status, api = env.Request(t, http.MethodPost, "/mall/app/trade/order", memberToken,
		map[string]any{"addressId": addressID})
	if status != http.StatusBadRequest || !strings.Contains(api.Msg, "金额") {
		t.Fatalf("越界金额下单应 400 且文案点名金额，实际 HTTP %d code %d msg %q",
			status, api.Code, api.Msg)
	}
	var orderCount int64
	if err := env.DB.Raw("SELECT COUNT(*) FROM trade_order").Row().Scan(&orderCount); err != nil {
		t.Fatalf("统计订单: %v", err)
	}
	if orderCount != 0 {
		t.Fatalf("越界下单不应落订单，实际 %d 笔", orderCount)
	}
	if got := tradeSKUStock(t, env, adminToken, spuID); got != 5 {
		t.Fatalf("越界下单不应扣库存，库存应仍为 5，实际 %d", got)
	}
}

// TestIntegrationTradePayReusedClosedOrExpiredPayOrder 复用已关闭/过期 pay
// 单：/pay 不再 Submit（避免 pay 侧永久 409），同事务关闭 mall 订单（40，
// close_reason 注明失效原因）+ 回补库存，返回 409 提示重新下单。
func TestIntegrationTradePayReusedClosedOrExpiredPayOrder(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	memberID, memberToken := payTestEnvMember(t, env, adminToken, "13891009002")
	spuID, skuID := tradeCreateSaleableSPU(t, env, adminToken, "失效支付单商品", "10.00", 5)
	addressID := tradeInsertAddress(t, env, memberID, "失效支付单用户")

	// 场景一：pay 单已关闭（30）。
	tradeAddCart(t, env, memberToken, skuID, 2)
	orderClosed := tradeCreateOrder(t, env, memberToken, addressID, "pay 单已关闭")
	idClosed := int64(orderClosed["id"].(float64))
	payClosed := payFindPayOrder(t, env, orderClosed["no"].(string))
	if err := env.DB.Exec("UPDATE pay_order SET status = ? WHERE id = ?",
		paymodel.OrderStatusClosed, payClosed.ID).Error; err != nil {
		t.Fatalf("直改 pay 单状态: %v", err)
	}
	status, api := env.Request(t, http.MethodPost,
		"/mall/app/trade/order/"+itoa(idClosed)+"/pay", memberToken,
		map[string]any{"channelCode": "mock"})
	if status != http.StatusConflict || !strings.Contains(api.Msg, "重新下单") {
		t.Fatalf("已关闭 pay 单发起支付应 409 提示重新下单，实际 HTTP %d code %d msg %q",
			status, api.Code, api.Msg)
	}
	mallRow := payReadMallOrder(t, env, idClosed)
	if mallRow.Status != mallmodel.TradeOrderStatusClosed || mallRow.CloseTime == nil ||
		!strings.Contains(mallRow.CloseReason, "支付单已关闭") {
		t.Fatalf("已关闭 pay 单应关闭 mall 订单 40 并落 close_time/reason：%+v", mallRow)
	}
	if payCountExtensions(t, env, payClosed.ID) != 0 {
		t.Fatalf("失效 pay 单不应再发起支付（extension 应为 0）")
	}
	if got := tradeSKUStock(t, env, adminToken, spuID); got != 5 {
		t.Fatalf("关单应回补库存至 5，实际 %d", got)
	}

	// 场景二：pay 单待支付但已过期（expire_time 已过）。
	tradeAddCart(t, env, memberToken, skuID, 1)
	orderExpired := tradeCreateOrder(t, env, memberToken, addressID, "pay 单已过期")
	idExpired := int64(orderExpired["id"].(float64))
	payExpired := payFindPayOrder(t, env, orderExpired["no"].(string))
	if err := env.DB.Exec("UPDATE pay_order SET expire_time = ? WHERE id = ?",
		time.Now().Add(-time.Hour), payExpired.ID).Error; err != nil {
		t.Fatalf("直改 pay 单过期时间: %v", err)
	}
	status, api = env.Request(t, http.MethodPost,
		"/mall/app/trade/order/"+itoa(idExpired)+"/pay", memberToken,
		map[string]any{"channelCode": "mock"})
	if status != http.StatusConflict || !strings.Contains(api.Msg, "重新下单") ||
		!strings.Contains(api.Msg, "过期") {
		t.Fatalf("已过期 pay 单发起支付应 409 提示过期并重新下单，实际 HTTP %d code %d msg %q",
			status, api.Code, api.Msg)
	}
	mallRow = payReadMallOrder(t, env, idExpired)
	if mallRow.Status != mallmodel.TradeOrderStatusClosed || mallRow.CloseTime == nil ||
		!strings.Contains(mallRow.CloseReason, "支付单已过期") {
		t.Fatalf("已过期 pay 单应关闭 mall 订单 40 并落 close_time/reason：%+v", mallRow)
	}
	if payCountExtensions(t, env, payExpired.ID) != 0 {
		t.Fatalf("过期 pay 单不应再发起支付（extension 应为 0）")
	}
	if got := tradeSKUStock(t, env, adminToken, spuID); got != 5 {
		t.Fatalf("关单应回补库存至 5，实际 %d", got)
	}
}

// TestIntegrationTradeCreateOrderDeletesOnlySettledCarts 下单清购物车只删本次
// 实际结算的购物车行 ID（不按 selected=1 全删）：下单事务读完选中项后阻塞在
// SKU 行锁（测试持锁），期间会员新加购一条 selected=1 的行并提交；放锁后
// 下单成功，新加购行必须保留（旧实现按 selected=1 全删会把并发新行一起删掉）。
func TestIntegrationTradeCreateOrderDeletesOnlySettledCarts(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	_, skuA := tradeCreateSaleableSPU(t, env, adminToken, "结算清车商品A", "4.00", 10)
	_, skuB := tradeCreateSaleableSPU(t, env, adminToken, "结算清车商品B", "5.00", 10)
	memberID := tradeAdminCreateMember(t, env, adminToken, "13891009003")
	memberToken := tradeMemberToken(t, env, memberID)
	addressID := tradeInsertAddress(t, env, memberID, "清车用户")

	tradeAddCart(t, env, memberToken, skuA, 1)

	// 持住 SKU A 行锁：下单事务在「读选中项 → 扣库存」之间停在扣库存
	// （已建立选中购物车快照、尚未清购物车）。
	sqlDB, err := env.DB.DB()
	if err != nil {
		t.Fatalf("取底层 sql.DB: %v", err)
	}
	lockTx, err := sqlDB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("开启锁事务: %v", err)
	}
	defer lockTx.Rollback()
	var lockedID int64
	if err := lockTx.QueryRow("SELECT id FROM product_sku WHERE id = ? FOR UPDATE", skuA).Scan(&lockedID); err != nil {
		t.Fatalf("锁定 SKU 行: %v", err)
	}

	type createResult struct {
		status int
		code   int
		msg    string
		data   string
	}
	done := make(chan createResult, 1)
	go func() {
		status, api := env.Request(t, http.MethodPost, "/mall/app/trade/order", memberToken,
			map[string]any{"addressId": addressID})
		done <- createResult{status: status, code: api.Code, msg: api.Msg, data: string(api.Data)}
	}()

	// 等下单事务确实阻塞在库存行锁上（已读完选中项）。
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waits int
		if err := env.DB.Raw("SELECT COUNT(*) FROM performance_schema.data_lock_waits").Scan(&waits).Error; err != nil {
			t.Fatalf("查询锁等待: %v", err)
		}
		if waits > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待下单事务阻塞在库存行锁超时")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 并发期间会员新加购 B（selected=1）并提交。
	tradeAddCart(t, env, memberToken, skuB, 1)

	// 放锁：下单继续完成。
	if err := lockTx.Rollback(); err != nil {
		t.Fatalf("释放锁事务: %v", err)
	}
	result := <-done
	if result.status != http.StatusOK || result.code != 0 {
		t.Fatalf("下单失败：HTTP %d code %d msg %q", result.status, result.code, result.msg)
	}
	orderID := int64(parseJSON(t, result.data)["id"].(float64))

	// 订单只结算 A；购物车应保留新加购的 B（A 已删）。
	status, api := env.Request(t, http.MethodGet, "/mall/app/trade/order/"+itoa(orderID), memberToken, nil)
	mustOK(t, "订单详情", status, api)
	detail := parseJSON(t, string(api.Data))
	items := detail["items"].([]any)
	if len(items) != 1 || int64(items[0].(map[string]any)["skuId"].(float64)) != skuA {
		t.Fatalf("订单应只结算 A（1 行）：%s", api.Data)
	}

	status, api = env.Request(t, http.MethodGet, "/mall/app/cart", memberToken, nil)
	mustOK(t, "购物车列表", status, api)
	cart := parseJSON(t, string(api.Data))
	cartItems := cart["items"].([]any)
	if len(cartItems) != 1 {
		t.Fatalf("购物车应只保留并发新加购的 B（1 行），实际 %d 行：%s", len(cartItems), api.Data)
	}
	kept := cartItems[0].(map[string]any)
	if int64(kept["skuId"].(float64)) != skuB || kept["selected"] != float64(1) {
		t.Fatalf("保留行应为新加购 B 且 selected=1：%s", api.Data)
	}
}

// TestIntegrationTradeDeleteCartAllOrNothing 批量删除购物车全或无：ids 含
// 本人 ID + 他人/不存在 ID 时 404 且整体回滚（本人行仍在，无部分删除）；
// 重复 ID 去重后正常删除。
func TestIntegrationTradeDeleteCartAllOrNothing(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	_, skuID := tradeCreateSaleableSPU(t, env, adminToken, "批量删车商品", "6.00", 10)
	memberA := tradeAdminCreateMember(t, env, adminToken, "13891009004")
	tokenA := tradeMemberToken(t, env, memberA)
	memberB := tradeAdminCreateMember(t, env, adminToken, "13891009005")
	tokenB := tradeMemberToken(t, env, memberB)

	tradeAddCart(t, env, tokenA, skuID, 1)
	tradeAddCart(t, env, tokenB, skuID, 1)
	cartA := tradeCartFirstID(t, env, tokenA)
	cartB := tradeCartFirstID(t, env, tokenB)

	// 混合本人 + 他人 ID：404 且本人行仍在（全或无）。
	status, api := env.Request(t, http.MethodPost, "/mall/app/cart/delete", tokenA,
		map[string]any{"ids": []int64{cartA, cartB}})
	if status != http.StatusNotFound {
		t.Fatalf("混合他人购物车 ID 删除应 404，实际 HTTP %d code %d msg %q", status, api.Code, api.Msg)
	}
	status, api = env.Request(t, http.MethodGet, "/mall/app/cart", tokenA, nil)
	mustOK(t, "A 购物车回读", status, api)
	if items := parseJSON(t, string(api.Data))["items"].([]any); len(items) != 1 ||
		int64(items[0].(map[string]any)["id"].(float64)) != cartA {
		t.Fatalf("混合删除失败后 A 的购物车行应仍在：%s", api.Data)
	}
	status, api = env.Request(t, http.MethodGet, "/mall/app/cart", tokenB, nil)
	mustOK(t, "B 购物车回读", status, api)
	if items := parseJSON(t, string(api.Data))["items"].([]any); len(items) != 1 {
		t.Fatalf("混合删除失败后 B 的购物车行应仍在：%s", api.Data)
	}

	// 混合本人 + 不存在 ID：404 且本人行仍在。
	status, api = env.Request(t, http.MethodPost, "/mall/app/cart/delete", tokenA,
		map[string]any{"ids": []int64{cartA, 999999999}})
	if status != http.StatusNotFound {
		t.Fatalf("混合不存在购物车 ID 删除应 404，实际 HTTP %d code %d msg %q", status, api.Code, api.Msg)
	}
	status, api = env.Request(t, http.MethodGet, "/mall/app/cart", tokenA, nil)
	mustOK(t, "A 购物车再回读", status, api)
	if items := parseJSON(t, string(api.Data))["items"].([]any); len(items) != 1 {
		t.Fatalf("失败后 A 的购物车行应仍在：%s", api.Data)
	}

	// 重复 ID 去重后删除成功。
	status, api = env.Request(t, http.MethodPost, "/mall/app/cart/delete", tokenA,
		map[string]any{"ids": []int64{cartA, cartA}})
	mustOK(t, "重复 ID 删除购物车行", status, api)
	status, api = env.Request(t, http.MethodGet, "/mall/app/cart", tokenA, nil)
	mustOK(t, "A 购物车清空回读", status, api)
	if items := parseJSON(t, string(api.Data))["items"].([]any); len(items) != 0 {
		t.Fatalf("重复 ID 删除后购物车应为空：%s", api.Data)
	}
}

// TestIntegrationPointConfigUpperBound 积分配置超上界 400（文案点名越界值与
// 期望上界），上界 1000 合法可保存回读。
func TestIntegrationPointConfigUpperBound(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")

	status, api := env.Request(t, http.MethodPut, "/mall/point-config", adminToken,
		map[string]any{"pointPerYuan": 1001})
	if status != http.StatusBadRequest || !strings.Contains(api.Msg, "1001") ||
		!strings.Contains(api.Msg, "1000") {
		t.Fatalf("pointPerYuan=1001 应 400 且文案点名值与上界，实际 HTTP %d code %d msg %q",
			status, api.Code, api.Msg)
	}
	status, api = env.Request(t, http.MethodPut, "/mall/point-config", adminToken,
		map[string]any{"pointPerYuan": 1000})
	mustOK(t, "pointPerYuan=1000 上界保存", status, api)
	status, api = env.Request(t, http.MethodGet, "/mall/point-config", adminToken, nil)
	mustOK(t, "pointPerYuan 回读", status, api)
	if got := int(parseJSON(t, string(api.Data))["pointPerYuan"].(float64)); got != 1000 {
		t.Fatalf("回读 pointPerYuan 应为 1000，实际 %d", got)
	}
}

// TestIntegrationTradeAddCartMergeCap 加购合并数量超 MaxOrderItemCount(999)
// 拒绝：999 + 1 → 409 且原行保持 999；500 + 499 = 999 边界允许，再 +1 → 409。
func TestIntegrationTradeAddCartMergeCap(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	_, skuID := tradeCreateSaleableSPU(t, env, adminToken, "加购上限商品", "2.00", 10)
	memberID := tradeAdminCreateMember(t, env, adminToken, "13891009006")
	memberToken := tradeMemberToken(t, env, memberID)

	tradeAddCart(t, env, memberToken, skuID, 999)
	status, api := env.Request(t, http.MethodPost, "/mall/app/cart", memberToken,
		map[string]any{"skuId": skuID, "count": 1})
	if status != http.StatusConflict || !strings.Contains(api.Msg, "1000") ||
		!strings.Contains(api.Msg, "999") {
		t.Fatalf("合并后 1000 应 409 且文案点名合并值与上限 999，实际 HTTP %d code %d msg %q",
			status, api.Code, api.Msg)
	}

	// 原行数量保持 999。
	status, api = env.Request(t, http.MethodGet, "/mall/app/cart", memberToken, nil)
	mustOK(t, "购物车回读", status, api)
	items := parseJSON(t, string(api.Data))["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["count"] != float64(999) {
		t.Fatalf("超上限加购后原行应保持 count=999：%s", api.Data)
	}
	cartID := int64(items[0].(map[string]any)["id"].(float64))

	// 边界：改为 500 后加 499 = 999 合法；再加 1 → 409。
	status, api = env.Request(t, http.MethodPut, "/mall/app/cart/"+itoa(cartID)+"/count", memberToken,
		map[string]any{"count": 500})
	mustOK(t, "改数量为 500", status, api)
	tradeAddCart(t, env, memberToken, skuID, 499)
	status, api = env.Request(t, http.MethodGet, "/mall/app/cart", memberToken, nil)
	mustOK(t, "购物车边界回读", status, api)
	items = parseJSON(t, string(api.Data))["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["count"] != float64(999) {
		t.Fatalf("500+499 应合并为 999：%s", api.Data)
	}
	status, api = env.Request(t, http.MethodPost, "/mall/app/cart", memberToken,
		map[string]any{"skuId": skuID, "count": 1})
	if status != http.StatusConflict {
		t.Fatalf("999+1 应 409，实际 HTTP %d code %d msg %q", status, api.Code, api.Msg)
	}
}

// TestIntegrationTradeAppAddCartRequiresTenant AppAddCart 缺租户上下文时
// fail-closed 返回 401（不落 tenant_id=0 脏数据、不触碰 repo）。
func TestIntegrationTradeAppAddCartRequiresTenant(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	svc := mallservice.New(mallrepo.New(env.DB))
	err := svc.AppAddCart(context.Background(), 1, &malldto.AppCartAddReq{SKUID: 1, Count: 1})
	if err == nil {
		t.Fatalf("无租户上下文加购应拒绝")
	}
	e, ok := xerr.As(err)
	if !ok || e.Status != http.StatusUnauthorized {
		t.Fatalf("无租户上下文加购应 401，实际 %v", err)
	}
}

// TestIntegrationTradeValidationMessages 交易域用户可见错误文案补齐非法值
// 与期望格式：订单状态过滤（C 端/管理端/导出三处）、selected、时间布局。
func TestIntegrationTradeValidationMessages(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")

	// 管理端订单分页与导出：状态过滤 99 → 400，文案含非法值与五态枚举。
	for _, path := range []string{
		"/mall/trade/order/page?pageNo=1&pageSize=10&status=99",
		"/mall/trade/order/export-excel?status=99",
	} {
		status, api := env.Request(t, http.MethodGet, path, adminToken, nil)
		if status != http.StatusBadRequest || !strings.Contains(api.Msg, "99") ||
			!strings.Contains(api.Msg, "0 待支付") {
			t.Fatalf("%s 应 400 且文案含 99 与期望状态枚举，实际 HTTP %d code %d msg %q",
				path, status, api.Code, api.Msg)
		}
	}

	// 管理端时间格式错误：文案列出支持的全部 layouts。
	status, api := env.Request(t, http.MethodGet,
		"/mall/trade/order/page?pageNo=1&pageSize=10&startTime=bad", adminToken, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("非法开始时间应 400，实际 HTTP %d code %d msg %q", status, api.Code, api.Msg)
	}
	for _, want := range []string{"bad", "2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02"} {
		if !strings.Contains(api.Msg, want) {
			t.Fatalf("时间格式错误文案 %q 应含 %q", api.Msg, want)
		}
	}

	memberID := tradeAdminCreateMember(t, env, adminToken, "13891009007")
	memberToken := tradeMemberToken(t, env, memberID)

	// C 端订单分页非法状态过滤：文案含 99 与枚举。
	status, api = env.Request(t, http.MethodGet,
		"/mall/app/trade/order/page?pageNo=1&pageSize=10&status=99", memberToken, nil)
	if status != http.StatusBadRequest || !strings.Contains(api.Msg, "99") ||
		!strings.Contains(api.Msg, "0 待支付") {
		t.Fatalf("C 端非法状态过滤应 400 且文案含 99 与枚举，实际 HTTP %d code %d msg %q",
			status, api.Code, api.Msg)
	}

	// selected 非法值：文案含非法值与 0/1 期望。
	status, api = env.Request(t, http.MethodPut, "/mall/app/cart/1/selected", memberToken,
		map[string]any{"selected": 2})
	if status != http.StatusBadRequest || !strings.Contains(api.Msg, "2") ||
		!strings.Contains(api.Msg, "0") || !strings.Contains(api.Msg, "1") {
		t.Fatalf("selected=2 应 400 且文案含非法值与 0/1，实际 HTTP %d code %d msg %q",
			status, api.Code, api.Msg)
	}
}
