//go:build integration

// mall 商品域后端防线集成测试（issue #195，
// docs/mall-review-followup-spec.md §5.4–§5.6）：
//   - 多规格 SKU 结构校验：同一 SKU 内同一属性 ID 重复 / 同一 SPU 下两个 SKU
//     规格组合完全相同（忽略规格项顺序）→ 400，组合不同正常保存；
//   - SPU 图文详情 UTF-8 字节 65535 边界（≤ 允许、> 400、空允许、创建/更新
//     一致）；
//   - SPU 更新事务内复核主行存在且未软删：并发/已删除 SPU 更新返回 404 并整
//     事务回滚，不在已软删 SPU 下产生孤儿 SKU。
package mall_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-quick-code/go-admin-pro/internal/testutil"
)

// spuUpdateResult 是并发更新协程回传的响应快照（避免在子协程直接操作 testing.T）。
type spuUpdateResult struct {
	status int
	code   int
	msg    string
	data   string
}

// waitSPULockWait 等待后台更新事务阻塞在目标 SPU 主行记录锁上（精确匹配
// product_spu 表的等待锁与目标行 LOCK_DATA，避免其它任意锁等待造成误判）。
func waitSPULockWait(t *testing.T, env *testutil.IntegrationEnv, spuID int64) {
	t.Helper()
	const query = `
SELECT COUNT(*)
FROM performance_schema.data_lock_waits w
JOIN performance_schema.data_locks req ON w.REQUESTING_ENGINE_LOCK_ID = req.ENGINE_LOCK_ID
JOIN performance_schema.data_locks blk ON w.BLOCKING_ENGINE_LOCK_ID = blk.ENGINE_LOCK_ID
WHERE req.OBJECT_SCHEMA = DATABASE()
  AND req.OBJECT_NAME = 'product_spu'
  AND req.LOCK_TYPE = 'RECORD'
  AND req.LOCK_STATUS = 'WAITING'
  AND req.LOCK_DATA = ?
  AND blk.OBJECT_NAME = 'product_spu'
  AND blk.LOCK_TYPE = 'RECORD'`
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waits int
		if err := env.DB.Raw(query, fmt.Sprintf("%d", spuID)).Scan(&waits).Error; err != nil {
			t.Fatalf("查询锁等待: %v", err)
		}
		if waits > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待更新事务阻塞在 SPU 主行锁超时")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestIntegrationSPUUpdateMissingOrDeleted404 更新不存在或已软删的 SPU 返回
// 404「商品不存在」，不落库、不复活 SKU、不产生孤儿行。
func TestIntegrationSPUUpdateMissingOrDeleted404(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := env.Login(t, "admin", "123456")
	categoryID := mallCreateCategory(t, env, token, map[string]any{"name": "已删更新分类"})

	// 不存在 SPU → 404。
	status, api := env.Request(t, http.MethodPut, "/mall/product/spu", token, map[string]any{
		"id": 999999999, "categoryId": categoryID, "name": "不存在商品更新", "specType": 0,
		"skus": []map[string]any{{"price": "1.00"}},
	})
	if status != http.StatusNotFound || api.Code != 404 {
		t.Fatalf("更新不存在 SPU：HTTP %d code %d msg %q，期望 404", status, api.Code, api.Msg)
	}

	// 已软删 SPU → 404，且不产生未删除 SKU/孤儿行。
	spu := mallCreateSPU(t, env, token, map[string]any{
		"categoryId": categoryID, "name": "已删更新商品", "specType": 0,
		"skus": []map[string]any{{"price": "10.00", "stock": 2}},
	})
	spuID := int64(spu["id"].(float64))
	detail := stableSPUDetail(t, env, token, spuID)
	oldSKU := int64(detail["skus"].([]any)[0].(map[string]any)["id"].(float64))
	status, api = env.Request(t, http.MethodDelete, "/mall/product/spu/"+itoa(spuID), token, nil)
	mustOK(t, "删除 SPU", status, api)

	status, api = env.Request(t, http.MethodPut, "/mall/product/spu", token, map[string]any{
		"id": spuID, "categoryId": categoryID, "name": "已删更新商品-改", "specType": 0,
		"skus": []map[string]any{{"price": "99.00", "stock": 9}},
	})
	if status != http.StatusNotFound || api.Code != 404 {
		t.Fatalf("更新已软删 SPU：HTTP %d code %d msg %q，期望 404", status, api.Code, api.Msg)
	}
	if !strings.Contains(api.Msg, "商品不存在") {
		t.Fatalf("更新已软删 SPU 文案应含「商品不存在」，实际 %q", api.Msg)
	}

	var liveSKUs, totalSKUs int64
	if err := env.DB.Raw(
		"SELECT COUNT(*) FROM product_sku WHERE spu_id = ? AND deleted_at IS NULL", spuID,
	).Scan(&liveSKUs).Error; err != nil {
		t.Fatalf("统计未删 SKU: %v", err)
	}
	if err := env.DB.Raw(
		"SELECT COUNT(*) FROM product_sku WHERE spu_id = ?", spuID,
	).Scan(&totalSKUs).Error; err != nil {
		t.Fatalf("统计 SKU 行: %v", err)
	}
	if liveSKUs != 0 || totalSKUs != 1 {
		t.Fatalf("已软删 SPU 更新不应产生 SKU 行：live=%d total=%d（原 1 条已随删除软删）", liveSKUs, totalSKUs)
	}
	var name string
	if err := env.DB.Raw("SELECT name FROM product_spu WHERE id = ?", spuID).Scan(&name).Error; err != nil {
		t.Fatalf("读取 SPU 名称: %v", err)
	}
	if name != "已删更新商品" {
		t.Fatalf("已软删 SPU 更新不应改名，实际 %q", name)
	}
	if got := skuReplaceRawSKU(t, env, oldSKU); !got.DeletedAt.Valid {
		t.Fatalf("已删 SPU 的旧 SKU 不应复活")
	}
}

// TestIntegrationSPUUpdateConcurrentDeleteRollsBack 更新事务内复核 SPU 主行：
// 测试持 SPU 主行锁期间更新事务阻塞在锁上，随后并发软删该 SPU 并提交——
// 更新必须返回 404 并整事务回滚，不得在已软删 SPU 下新建/更新 SKU 形成孤儿
// 行（旧式全量替换与稳定 SKU ID 增量保存两条路径同样覆盖）。
func TestIntegrationSPUUpdateConcurrentDeleteRollsBack(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := env.Login(t, "admin", "123456")
	categoryID := mallCreateCategory(t, env, token, map[string]any{"name": "并发删SPU分类"})
	colorProp := mallCreateProperty(t, env, token, "颜色")
	red := mallCreatePropertyValue(t, env, token, colorProp, "红色")
	blue := mallCreatePropertyValue(t, env, token, colorProp, "蓝色")
	green := mallCreatePropertyValue(t, env, token, colorProp, "绿色")

	cases := []struct {
		name         string
		skuName      string
		createBody   map[string]any
		updateBody   func(spuID int64, detail map[string]any) map[string]any
		initialCount int64
	}{
		{
			name:    "旧式全量替换",
			skuName: "concurrent-delete-legacy",
			createBody: map[string]any{
				"categoryId": categoryID, "name": "并发删商品-旧式", "specType": 0,
				"skus": []map[string]any{{"price": "10.00", "stock": 2}},
			},
			updateBody: func(spuID int64, _ map[string]any) map[string]any {
				return map[string]any{
					"id": spuID, "categoryId": categoryID, "name": "并发删商品-旧式-改",
					"specType": 0,
					"skus":     []map[string]any{{"price": "99.00", "stock": 9}},
				}
			},
			initialCount: 1,
		},
		{
			name:    "稳定SKU增量保存",
			skuName: "concurrent-delete-incremental",
			createBody: map[string]any{
				"categoryId": categoryID, "name": "并发删商品-增量", "specType": 1,
				"skus": []map[string]any{
					{"properties": []map[string]any{{"propertyId": colorProp, "valueId": red}},
						"price": "10.00", "stock": 2, "first": true},
					{"properties": []map[string]any{{"propertyId": colorProp, "valueId": blue}},
						"price": "20.00", "stock": 3},
				},
			},
			updateBody: func(spuID int64, detail map[string]any) map[string]any {
				redSKU := stableSPUSKUByValueID(detail, red)
				return map[string]any{
					"id": spuID, "categoryId": categoryID, "name": "并发删商品-增量-改",
					"specType": 1,
					"skus": []map[string]any{
						{"id": int64(redSKU["id"].(float64)),
							"properties": []map[string]any{{"propertyId": colorProp, "valueId": red}},
							"price":      "99.00", "stock": 9, "first": true},
						{"properties": []map[string]any{{"propertyId": colorProp, "valueId": green}},
							"price": "88.00", "stock": 8},
					},
				}
			},
			initialCount: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spu := mallCreateSPU(t, env, token, tc.createBody)
			spuID := int64(spu["id"].(float64))
			detail := stableSPUDetail(t, env, token, spuID)
			oldName := detail["name"].(string)
			updateBody := tc.updateBody(spuID, detail)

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
			if err := lockTx.QueryRow(
				"SELECT id FROM product_spu WHERE id = ? AND deleted_at IS NULL FOR UPDATE", spuID,
			).Scan(&lockedID); err != nil {
				t.Fatalf("锁定 SPU 主行: %v", err)
			}

			done := make(chan spuUpdateResult, 1)
			go func() {
				status, api := env.Request(t, http.MethodPut, "/mall/product/spu", token, updateBody)
				done <- spuUpdateResult{status: status, code: api.Code, msg: api.Msg, data: string(api.Data)}
			}()

			// 更新事务先做前置查询（读快照尚可见 SPU），随后阻塞在 SPU 主行锁。
			waitSPULockWait(t, env, spuID)

			// 并发删除原子提交：软删其 SKU 与 SPU 主行。
			if _, err := lockTx.Exec(
				"UPDATE product_sku SET deleted_at = NOW() WHERE spu_id = ? AND deleted_at IS NULL", spuID,
			); err != nil {
				t.Fatalf("并发软删 SKU: %v", err)
			}
			if _, err := lockTx.Exec(
				"UPDATE product_spu SET deleted_at = NOW() WHERE id = ? AND deleted_at IS NULL", spuID,
			); err != nil {
				t.Fatalf("并发软删 SPU: %v", err)
			}
			if err := lockTx.Commit(); err != nil {
				t.Fatalf("提交并发删除事务: %v", err)
			}

			var res spuUpdateResult
			select {
			case res = <-done:
			case <-time.After(15 * time.Second):
				t.Fatalf("等待更新请求返回超时")
			}
			if res.status != http.StatusNotFound || res.code != 404 {
				t.Fatalf("并发删除后更新应返回 404，实际 HTTP %d code %d msg %q data=%s",
					res.status, res.code, res.msg, res.data)
			}
			if !strings.Contains(res.msg, "商品不存在") {
				t.Fatalf("并发删除后更新文案应含「商品不存在」，实际 %q", res.msg)
			}

			// 整事务回滚：SPU 名称不变，不产生未删除 SKU/孤儿行。
			var gotName string
			if err := env.DB.Raw("SELECT name FROM product_spu WHERE id = ?", spuID).Scan(&gotName).Error; err != nil {
				t.Fatalf("读取 SPU 名称: %v", err)
			}
			if gotName != oldName {
				t.Fatalf("并发删除后更新应整事务回滚，名称保持 %q，实际 %q", oldName, gotName)
			}
			var live, total int64
			if err := env.DB.Raw(
				"SELECT COUNT(*) FROM product_sku WHERE spu_id = ? AND deleted_at IS NULL", spuID,
			).Scan(&live).Error; err != nil {
				t.Fatalf("统计未删 SKU: %v", err)
			}
			if err := env.DB.Raw(
				"SELECT COUNT(*) FROM product_sku WHERE spu_id = ?", spuID,
			).Scan(&total).Error; err != nil {
				t.Fatalf("统计 SKU 行: %v", err)
			}
			if live != 0 {
				t.Fatalf("已软删 SPU 下不得留下未删除 SKU，实际 %d 行", live)
			}
			if total != tc.initialCount {
				t.Fatalf("失败更新不应新增 SKU 行：期望 %d 行，实际 %d 行", tc.initialCount, total)
			}
		})
	}
}

// TestIntegrationSPUDetailByteLimit SPU 图文详情按 UTF-8 字节数 65535 为界：
// 空值允许；恰好 65535 字节（ASCII 与中文）允许；超过 1 字节返回 400（非
// 数据库 500）；创建与更新口径一致，失败不改动存量。
func TestIntegrationSPUDetailByteLimit(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := env.Login(t, "admin", "123456")
	categoryID := mallCreateCategory(t, env, token, map[string]any{"name": "详情字节分类"})

	atLimitASCII := strings.Repeat("a", 65535)
	atLimitChinese := strings.Repeat("商", 21845) // 21845 × 3 = 65535 字节
	overASCII := strings.Repeat("a", 65536)
	overChinese := strings.Repeat("商", 21845) + "a" // 65536 字节

	// 创建：空值允许。
	emptySPU := mallCreateSPU(t, env, token, map[string]any{
		"categoryId": categoryID, "name": "详情空值商品", "specType": 0,
		"detail": "", "skus": []map[string]any{{"price": "1.00"}},
	})
	emptyID := int64(emptySPU["id"].(float64))
	if got := stableSPUDetail(t, env, token, emptyID)["detail"]; got != "" {
		t.Fatalf("空 detail 创建后应保持空字符串，实际 %v", got)
	}

	// 创建：恰好 65535 字节（ASCII / 中文）允许。
	for _, tc := range []struct {
		name   string
		detail string
	}{
		{"ASCII 边界允许", atLimitASCII},
		{"中文边界允许", atLimitChinese},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spu := mallCreateSPU(t, env, token, map[string]any{
				"categoryId": categoryID, "name": "详情" + tc.name, "specType": 0,
				"detail": tc.detail, "skus": []map[string]any{{"price": "1.00"}},
			})
			spuID := int64(spu["id"].(float64))
			got, _ := stableSPUDetail(t, env, token, spuID)["detail"].(string)
			if got != tc.detail {
				t.Fatalf("%s：详情应原样保存 %d 字节，实际 %d 字节", tc.name, len(tc.detail), len(got))
			}
		})
	}

	// 创建：超过 65535 字节返回 400（非 500），不落库。
	for _, tc := range []struct {
		name   string
		slug   string
		detail string
	}{
		{"ASCII 超 1 字节", "detail-over-ascii", overASCII},
		{"中文超 1 字节", "detail-over-chinese", overChinese},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, api := env.Request(t, http.MethodPost, "/mall/product/spu", token, map[string]any{
				"categoryId": categoryID, "name": tc.slug, "specType": 0,
				"detail": tc.detail, "skus": []map[string]any{{"price": "1.00"}},
			})
			if status != http.StatusBadRequest || api.Code != 400 {
				t.Fatalf("%s 创建：HTTP %d code %d msg %q，期望 400", tc.name, status, api.Code, api.Msg)
			}
			if !strings.Contains(api.Msg, "图文详情") || !strings.Contains(api.Msg, "65535") ||
				!strings.Contains(api.Msg, "字节") {
				t.Fatalf("%s 创建文案应说明图文详情与 65535 字节上限，实际 %q", tc.name, api.Msg)
			}
			status, api = env.Request(t, http.MethodGet, "/mall/product/spu/page?pageNo=1&pageSize=50&name="+tc.slug, token, nil)
			mustOK(t, tc.name+" 创建失败后分页", status, api)
			if got := len(mallPageList(t, api)); got != 0 {
				t.Fatalf("%s 创建应拒绝，实际落库 %d 条", tc.name, got)
			}
		})
	}

	// 更新：与创建同口径——恰好 65535 字节允许；超过返回 400 且不改动存量；
	// 更新为空值允许。
	spu := mallCreateSPU(t, env, token, map[string]any{
		"categoryId": categoryID, "name": "详情边界更新商品", "specType": 0,
		"detail": "<p>初始详情</p>", "skus": []map[string]any{{"price": "2.00"}},
	})
	spuID := int64(spu["id"].(float64))
	updateBody := func(detail string) map[string]any {
		return map[string]any{
			"id": spuID, "categoryId": categoryID, "name": "详情边界更新商品",
			"specType": 0, "detail": detail,
			"skus": []map[string]any{{"price": "2.00"}},
		}
	}
	for _, tc := range []struct {
		name   string
		detail string
	}{
		{"ASCII 边界允许", atLimitASCII},
		{"中文边界允许", atLimitChinese},
		{"空值允许", ""},
	} {
		t.Run("更新-"+tc.name, func(t *testing.T) {
			status, api := env.Request(t, http.MethodPut, "/mall/product/spu", token, updateBody(tc.detail))
			mustOK(t, "更新详情 "+tc.name, status, api)
			got, _ := stableSPUDetail(t, env, token, spuID)["detail"].(string)
			if got != tc.detail {
				t.Fatalf("更新-"+tc.name+"：详情应保存为 %d 字节，实际 %d 字节", len(tc.detail), len(got))
			}
		})
	}

	// 更新超限：先存回一个已知值，验证 400 不改动存量。
	status, api := env.Request(t, http.MethodPut, "/mall/product/spu", token, updateBody("<p>保留详情</p>"))
	mustOK(t, "更新详情为保留值", status, api)
	for _, tc := range []struct {
		name   string
		detail string
	}{
		{"ASCII 超 1 字节", overASCII},
		{"中文超 1 字节", overChinese},
	} {
		t.Run("更新-"+tc.name, func(t *testing.T) {
			status, api := env.Request(t, http.MethodPut, "/mall/product/spu", token, updateBody(tc.detail))
			if status != http.StatusBadRequest || api.Code != 400 {
				t.Fatalf("%s 更新：HTTP %d code %d msg %q，期望 400", tc.name, status, api.Code, api.Msg)
			}
			if !strings.Contains(api.Msg, "图文详情") || !strings.Contains(api.Msg, "65535") ||
				!strings.Contains(api.Msg, "字节") {
				t.Fatalf("%s 更新文案应说明图文详情与 65535 字节上限，实际 %q", tc.name, api.Msg)
			}
			got := stableSPUDetail(t, env, token, spuID)["detail"]
			if got != "<p>保留详情</p>" {
				t.Fatalf("%s 更新失败不应改动存量详情，实际 %v", tc.name, got)
			}
		})
	}
}

// TestIntegrationSPUDuplicateSKUCombination 多规格同一 SPU 下两个 SKU 的规格
// 项集合完全相同（忽略项顺序）→ 400 并指明冲突 SKU 序号；组合不同正常保存；
// 创建与更新口径一致，失败不落库/不改动。
func TestIntegrationSPUDuplicateSKUCombination(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := env.Login(t, "admin", "123456")
	categoryID := mallCreateCategory(t, env, token, map[string]any{"name": "重复规格组合分类"})
	colorProp := mallCreateProperty(t, env, token, "颜色")
	red := mallCreatePropertyValue(t, env, token, colorProp, "红色")
	blue := mallCreatePropertyValue(t, env, token, colorProp, "蓝色")
	versionProp := mallCreateProperty(t, env, token, "版本")
	std := mallCreatePropertyValue(t, env, token, versionProp, "标准")
	pro := mallCreatePropertyValue(t, env, token, versionProp, "专业版")

	prop := func(propertyID, valueID int64) map[string]any {
		return map[string]any{"propertyId": propertyID, "valueId": valueID}
	}

	// 创建：两条 SKU 组合相同（第二条规格项顺序颠倒）→ 400。
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"组合相同同序", map[string]any{
			"categoryId": categoryID, "name": "重复组合商品-同序", "specType": 1,
			"skus": []map[string]any{
				{"properties": []map[string]any{prop(colorProp, red), prop(versionProp, std)},
					"price": "10.00", "stock": 1},
				{"properties": []map[string]any{prop(colorProp, red), prop(versionProp, std)},
					"price": "11.00", "stock": 1},
			},
		}},
		{"组合相同乱序", map[string]any{
			"categoryId": categoryID, "name": "重复组合商品-乱序", "specType": 1,
			"skus": []map[string]any{
				{"properties": []map[string]any{prop(colorProp, red), prop(versionProp, std)},
					"price": "10.00", "stock": 1},
				{"properties": []map[string]any{prop(versionProp, std), prop(colorProp, red)},
					"price": "11.00", "stock": 1},
			},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, api := env.Request(t, http.MethodPost, "/mall/product/spu", token, tc.body)
			if status != http.StatusBadRequest || api.Code != 400 {
				t.Fatalf("%s：HTTP %d code %d msg %q，期望 400", tc.name, status, api.Code, api.Msg)
			}
			if !strings.Contains(api.Msg, "第 1 条") || !strings.Contains(api.Msg, "第 2 条") ||
				!strings.Contains(api.Msg, "规格组合重复") {
				t.Fatalf("%s 文案应指明冲突的两条 SKU 与原因，实际 %q", tc.name, api.Msg)
			}
		})
	}
	status, api := env.Request(t, http.MethodGet, "/mall/product/spu/page?pageNo=1&pageSize=50&name=重复组合商品", token, nil)
	mustOK(t, "重复组合创建失败后分页", status, api)
	if got := len(mallPageList(t, api)); got != 0 {
		t.Fatalf("重复规格组合创建应拒绝，实际落库 %d 条", got)
	}

	// 组合不同：颜色不同（值不同）与版本不同均应正常保存。
	spu := mallCreateSPU(t, env, token, map[string]any{
		"categoryId": categoryID, "name": "不同组合正常商品", "specType": 1,
		"skus": []map[string]any{
			{"properties": []map[string]any{prop(colorProp, red), prop(versionProp, std)},
				"price": "10.00", "stock": 5, "first": true},
			{"properties": []map[string]any{prop(versionProp, std), prop(colorProp, blue)},
				"price": "20.00", "stock": 3},
		},
	})
	spuID := int64(spu["id"].(float64))
	detail := stableSPUDetail(t, env, token, spuID)
	if skus := detail["skus"].([]any); len(skus) != 2 {
		t.Fatalf("组合不同应正常保存 2 条 SKU：%v", detail)
	}

	// 更新：提交两条相同组合（其中一条带现存 SKU ID）→ 400 且原数据不变。
	redSKU := int64(detail["skus"].([]any)[0].(map[string]any)["id"].(float64))
	status, api = env.Request(t, http.MethodPut, "/mall/product/spu", token, map[string]any{
		"id": spuID, "categoryId": categoryID, "name": "不同组合正常商品-改", "specType": 1,
		"skus": []map[string]any{
			{"id": redSKU, "properties": []map[string]any{prop(colorProp, red), prop(versionProp, pro)},
				"price": "99.00", "stock": 99},
			{"properties": []map[string]any{prop(versionProp, pro), prop(colorProp, red)},
				"price": "98.00", "stock": 98},
		},
	})
	if status != http.StatusBadRequest || api.Code != 400 {
		t.Fatalf("更新重复规格组合：HTTP %d code %d msg %q，期望 400", status, api.Code, api.Msg)
	}
	if !strings.Contains(api.Msg, "第 1 条") || !strings.Contains(api.Msg, "第 2 条") ||
		!strings.Contains(api.Msg, "规格组合重复") {
		t.Fatalf("更新重复组合文案应指明冲突的两条 SKU 与原因，实际 %q", api.Msg)
	}
	detail = stableSPUDetail(t, env, token, spuID)
	if detail["name"] != "不同组合正常商品" {
		t.Fatalf("失败更新不应改 SPU 名称：%v", detail["name"])
	}
	if skus := detail["skus"].([]any); len(skus) != 2 {
		t.Fatalf("失败更新不应改变 SKU 集：%v", detail)
	}
	if got := stableSPUSKUByID(detail, redSKU); got == nil || got["price"] != "10.00" {
		t.Fatalf("失败更新不应改动保留 SKU：%v", got)
	}
}

// TestIntegrationSPUDuplicatePropertyInSameSKU 多规格同一 SKU 内同一属性 ID
// 出现多次（即使属性值不同）→ 400 并指明第几条 SKU 与重复属性；创建与更新
// 口径一致，失败不落库/不改动既有数据。
func TestIntegrationSPUDuplicatePropertyInSameSKU(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := env.Login(t, "admin", "123456")
	categoryID := mallCreateCategory(t, env, token, map[string]any{"name": "同SKU重复属性分类"})
	colorProp := mallCreateProperty(t, env, token, "颜色")
	red := mallCreatePropertyValue(t, env, token, colorProp, "红色")
	blue := mallCreatePropertyValue(t, env, token, colorProp, "蓝色")

	dupProps := []map[string]any{
		{"propertyId": colorProp, "valueId": red},
		{"propertyId": colorProp, "valueId": blue},
	}

	// 创建：同一 SKU 声明两次颜色属性 → 400，落库 0 条。
	status, api := env.Request(t, http.MethodPost, "/mall/product/spu", token, map[string]any{
		"categoryId": categoryID, "name": "同SKU重复属性商品", "specType": 1,
		"skus": []map[string]any{
			{"properties": dupProps, "price": "10.00", "stock": 1},
		},
	})
	if status != http.StatusBadRequest || api.Code != 400 {
		t.Fatalf("创建同 SKU 重复属性：HTTP %d code %d msg %q，期望 400", status, api.Code, api.Msg)
	}
	if !strings.Contains(api.Msg, "第 1 条 SKU") || !strings.Contains(api.Msg, "属性") {
		t.Fatalf("文案应指明第 1 条 SKU 与重复属性，实际 %q", api.Msg)
	}
	status, api = env.Request(t, http.MethodGet, "/mall/product/spu/page?pageNo=1&pageSize=50&name=同SKU重复属性商品", token, nil)
	mustOK(t, "重复属性创建失败后分页", status, api)
	if got := len(mallPageList(t, api)); got != 0 {
		t.Fatalf("同 SKU 重复属性创建应拒绝，实际落库 %d 条", got)
	}

	// 更新：先合法创建多规格（红/蓝），再提交同 SKU 重复颜色属性 → 400 且原数据不变。
	spu := mallCreateSPU(t, env, token, map[string]any{
		"categoryId": categoryID, "name": "同SKU重复属性更新商品", "specType": 1,
		"skus": []map[string]any{
			{"properties": []map[string]any{{"propertyId": colorProp, "valueId": red}},
				"price": "10.00", "stock": 5, "first": true},
			{"properties": []map[string]any{{"propertyId": colorProp, "valueId": blue}},
				"price": "20.00", "stock": 3},
		},
	})
	spuID := int64(spu["id"].(float64))
	status, api = env.Request(t, http.MethodPut, "/mall/product/spu", token, map[string]any{
		"id": spuID, "categoryId": categoryID, "name": "同SKU重复属性更新商品-改", "specType": 1,
		"skus": []map[string]any{
			{"properties": dupProps, "price": "99.00", "stock": 99},
		},
	})
	if status != http.StatusBadRequest || api.Code != 400 {
		t.Fatalf("更新同 SKU 重复属性：HTTP %d code %d msg %q，期望 400", status, api.Code, api.Msg)
	}
	if !strings.Contains(api.Msg, "第 1 条 SKU") || !strings.Contains(api.Msg, "属性") {
		t.Fatalf("更新文案应指明第 1 条 SKU 与重复属性，实际 %q", api.Msg)
	}
	detail := stableSPUDetail(t, env, token, spuID)
	if detail["name"] != "同SKU重复属性更新商品" {
		t.Fatalf("失败更新不应改 SPU 名称：%v", detail["name"])
	}
	if skus := detail["skus"].([]any); len(skus) != 2 {
		t.Fatalf("失败更新不应改变 SKU 集：%v", detail)
	}
}
