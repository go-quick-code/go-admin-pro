//go:build integration

// mall 交易域 PR #184 审查修复回归测试（真实 router + MySQL）：
//   - 下单清购物车按本次实际结算的 cart ID 删除（并发新加购的选中行保留）。
package mall_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/go-quick-code/go-admin-pro/internal/testutil"
)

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
