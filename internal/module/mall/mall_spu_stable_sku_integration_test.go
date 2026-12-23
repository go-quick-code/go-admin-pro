//go:build integration

// mall SPU 稳定 SKU ID 增量保存集成测试（issue #191，
// docs/mall-review-followup-spec.md §3）：
//   - 创建携带非零 SKU ID → 400；
//   - 更新携带非本 SPU/跨租户/不存在/已软删 SKU ID 统一 400「SKU 不属于该商品」，
//     同请求重复 SKU ID → 400，且失败事务不落任何改动；
//   - 增量更新：携带现存 ID 原地更新保留行 ID、不带 ID 新建、未提交的现存 SKU
//     无条件软删且不再可售；规格快照名称仍由服务端按主数据反查写定；
//   - 全部 SKU 不带 ID 的请求继续走旧式全量替换；
//   - 待支付订单取消/超时关单：保留 SKU 回补同一可售行；移除后软删的 SKU 回补
//     落旧行且不复活销售。
package mall_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	inframodel "github.com/go-quick-code/go-admin-pro/internal/module/infra/model"
	mallmodel "github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	mallservice "github.com/go-quick-code/go-admin-pro/internal/module/mall/service"
	"github.com/go-quick-code/go-admin-pro/internal/testutil"
)

// stableSPUDetail 读 SPU 详情。
func stableSPUDetail(t *testing.T, env *testutil.IntegrationEnv, token string, spuID int64) map[string]any {
	t.Helper()
	status, api := env.Request(t, http.MethodGet, "/mall/product/spu/"+itoa(spuID), token, nil)
	mustOK(t, "SPU 详情", status, api)
	return parseJSON(t, string(api.Data))
}

// stableSPUSKUByID 在详情 skus 中按 ID 找 SKU（未找到返回 nil）。
func stableSPUSKUByID(detail map[string]any, skuID int64) map[string]any {
	skus, _ := detail["skus"].([]any)
	for _, item := range skus {
		sku := item.(map[string]any)
		if int64(sku["id"].(float64)) == skuID {
			return sku
		}
	}
	return nil
}

// stableSPUSKUByValueID 在详情 skus 中按唯一规格值 ID 找 SKU（未找到返回 nil）。
func stableSPUSKUByValueID(detail map[string]any, valueID int64) map[string]any {
	skus, _ := detail["skus"].([]any)
	for _, item := range skus {
		sku := item.(map[string]any)
		props, _ := sku["properties"].([]any)
		if len(props) == 1 {
			prop := props[0].(map[string]any)
			if int64(prop["valueId"].(float64)) == valueID {
				return sku
			}
		}
	}
	return nil
}

// TestIntegrationSPUCreateRejectsSKUID 创建 SPU 携带非零 SKU ID 必须 400 且
// 不落库（单规格与多规格同等对待）。
func TestIntegrationSPUCreateRejectsSKUID(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := env.Login(t, "admin", "123456")
	categoryID := mallCreateCategory(t, env, token, map[string]any{"name": "带ID创建分类"})
	colorProp := mallCreateProperty(t, env, token, "颜色")
	red := mallCreatePropertyValue(t, env, token, colorProp, "红色")

	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"单规格携带 SKU ID", map[string]any{
			"categoryId": categoryID, "name": "带ID单规格", "specType": 0,
			"skus": []map[string]any{{"id": 12345, "price": "1.00"}},
		}},
		{"多规格第二条携带 SKU ID", map[string]any{
			"categoryId": categoryID, "name": "带ID多规格", "specType": 1,
			"skus": []map[string]any{
				{"properties": []map[string]any{{"propertyId": colorProp, "valueId": red}}, "price": "1.00"},
				{"properties": []map[string]any{{"propertyId": colorProp, "valueId": red}}, "id": 67890, "price": "2.00"},
			},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, api := env.Request(t, http.MethodPost, "/mall/product/spu", token, tc.body)
			if status != http.StatusBadRequest || api.Code != 400 {
				t.Fatalf("%s：HTTP %d code %d msg %q，期望 400", tc.name, status, api.Code, api.Msg)
			}
			if !strings.Contains(api.Msg, "SKU") {
				t.Fatalf("%s 文案应指明 SKU：%q", tc.name, api.Msg)
			}
		})
	}

	status, api := env.Request(t, http.MethodGet, "/mall/product/spu/page?pageNo=1&pageSize=50&name=带ID", token, nil)
	mustOK(t, "带 ID 创建失败后分页", status, api)
	if got := len(mallPageList(t, api)); got != 0 {
		t.Fatalf("携带 SKU ID 创建应全部拒绝，实际落库 %d 条", got)
	}
}

// TestIntegrationSPUStableSKUIDIncrementalUpdate 增量更新：携带本 SPU 现存 SKU
// ID 原地更新并保留行 ID（规格快照名称仍由服务端按主数据写定）、不带 ID 的
// 提交项新建、未提交的现存 SKU 无条件软删且不再可售。
func TestIntegrationSPUStableSKUIDIncrementalUpdate(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := env.Login(t, "admin", "123456")
	categoryID := mallCreateCategory(t, env, token, map[string]any{"name": "稳定SKU分类"})
	colorProp := mallCreateProperty(t, env, token, "颜色")
	red := mallCreatePropertyValue(t, env, token, colorProp, "红色")
	blue := mallCreatePropertyValue(t, env, token, colorProp, "蓝色")
	green := mallCreatePropertyValue(t, env, token, colorProp, "绿色")

	spu := mallCreateSPU(t, env, token, map[string]any{
		"categoryId": categoryID, "name": "稳定SKU商品", "specType": 1, "status": 1,
		"skus": []map[string]any{
			{"properties": []map[string]any{{"propertyId": colorProp, "valueId": red}},
				"price": "10.00", "stock": 5, "first": true},
			{"properties": []map[string]any{{"propertyId": colorProp, "valueId": blue}},
				"price": "20.00", "stock": 3},
		},
	})
	spuID := int64(spu["id"].(float64))
	detail := stableSPUDetail(t, env, token, spuID)
	redSKU := stableSPUSKUByValueID(detail, red)
	blueSKU := stableSPUSKUByValueID(detail, blue)
	if redSKU == nil || blueSKU == nil {
		t.Fatalf("初始详情应含红/蓝两条 SKU：%v", detail)
	}
	redID := int64(redSKU["id"].(float64))
	blueID := int64(blueSKU["id"].(float64))

	// 增量更新：保留红（改价/库存/图 + 伪造快照名称，服务端应忽略）、
	// 新建绿（不带 ID）、移除蓝（不提交）。
	status, api := env.Request(t, http.MethodPut, "/mall/product/spu", token, map[string]any{
		"id": spuID, "categoryId": categoryID, "name": "稳定SKU商品-改",
		"specType": 1,
		"skus": []map[string]any{
			{
				"id": redID,
				"properties": []map[string]any{{
					"propertyId": colorProp, "valueId": red,
					"propertyName": "伪造属性", "valueName": "伪造值",
				}},
				"price": "11.00", "marketPrice": "12.00",
				"picUrl": "https://cdn.example.com/red.png", "stock": 7, "first": true,
			},
			{
				"properties": []map[string]any{{"propertyId": colorProp, "valueId": green}},
				"price":      "30.00", "stock": 4,
			},
		},
	})
	mustOK(t, "稳定 SKU ID 增量更新", status, api)

	detail = stableSPUDetail(t, env, token, spuID)
	if detail["name"] != "稳定SKU商品-改" {
		t.Fatalf("SPU 名称应更新：%v", detail)
	}
	if skus := detail["skus"].([]any); len(skus) != 2 {
		t.Fatalf("更新后应 2 条 SKU（保留 + 新建）：%v", detail)
	}
	kept := stableSPUSKUByID(detail, redID)
	if kept == nil {
		t.Fatalf("保留的 SKU 应保留原行 ID %d：%v", redID, detail)
	}
	if kept["price"] != "11.00" || kept["marketPrice"] != "12.00" ||
		kept["stock"] != float64(7) || kept["picUrl"] != "https://cdn.example.com/red.png" ||
		kept["first"] != float64(1) {
		t.Fatalf("保留 SKU 应按提交值原地更新：%v", kept)
	}
	keptProps := kept["properties"].([]any)
	keptProp := keptProps[0].(map[string]any)
	if keptProp["propertyName"] != "颜色" || keptProp["valueName"] != "红色" ||
		keptProp["propertyId"] != float64(colorProp) || keptProp["valueId"] != float64(red) {
		t.Fatalf("规格快照名称应由服务端按主数据反查写定：%v", keptProp)
	}
	if stableSPUSKUByID(detail, blueID) != nil {
		t.Fatalf("未提交的旧 SKU %d 不应再出现在详情：%v", blueID, detail)
	}
	newSKU := stableSPUSKUByValueID(detail, green)
	if newSKU == nil {
		t.Fatalf("不带 ID 的提交项应新建 SKU：%v", detail)
	}
	newID := int64(newSKU["id"].(float64))
	if newID == 0 || newID == redID || newID == blueID {
		t.Fatalf("新建 SKU 应获得新 ID，实际 %d（保留 %d / 旧 %d）", newID, redID, blueID)
	}
	newProp := newSKU["properties"].([]any)[0].(map[string]any)
	if newProp["propertyName"] != "颜色" || newProp["valueName"] != "绿色" {
		t.Fatalf("新建 SKU 规格快照名称应由服务端反查：%v", newProp)
	}

	// 直查镜像：保留行未软删；未提交的蓝 SKU 被无条件软删且库存原值不动。
	keptRow := skuReplaceRawSKU(t, env, redID)
	if keptRow.DeletedAt.Valid || keptRow.Stock != 7 {
		t.Fatalf("保留 SKU 行应未删且库存 7：deleted=%v stock=%d", keptRow.DeletedAt.Valid, keptRow.Stock)
	}
	removedRow := skuReplaceRawSKU(t, env, blueID)
	if !removedRow.DeletedAt.Valid {
		t.Fatalf("未提交的旧 SKU 应被软删")
	}
	if removedRow.Stock != 3 {
		t.Fatalf("软删旧 SKU 库存不应被改动，实际 %d", removedRow.Stock)
	}
	if removedRow.SPUID != spuID {
		t.Fatalf("旧 SKU 仍归属原 SPU：%d", removedRow.SPUID)
	}

	// 售卖边界：保留 SKU 仍可加购；已移除的软删 SKU 不可再加购（404）。
	memberID := tradeAdminCreateMember(t, env, token, "13897002001")
	memberToken := tradeMemberToken(t, env, memberID)
	status, api = env.Request(t, http.MethodPost, "/mall/app/cart", memberToken, map[string]any{"skuId": redID, "count": 1})
	mustOK(t, "保留 SKU 加购", status, api)
	status, api = env.Request(t, http.MethodPost, "/mall/app/cart", memberToken, map[string]any{"skuId": blueID, "count": 1})
	if status != http.StatusNotFound || api.Code != 404 {
		t.Fatalf("已移除软删 SKU 加购：HTTP %d code %d msg %q，期望 404", status, api.Code, api.Msg)
	}
}

// TestIntegrationSPUStableSKUIDErrorMatrix 增量更新错误矩阵：携带不存在/
// 本租户其它 SPU/跨租户/已软删的 SKU ID 一律 400 统一文案「SKU 不属于该
// 商品」（不区分存在性），同一请求重复 SKU ID → 400；失败请求不落任何改动。
func TestIntegrationSPUStableSKUIDErrorMatrix(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	categoryID := mallCreateCategory(t, env, adminToken, map[string]any{"name": "错误矩阵分类"})
	colorProp := mallCreateProperty(t, env, adminToken, "颜色")
	red := mallCreatePropertyValue(t, env, adminToken, colorProp, "红色")
	blue := mallCreatePropertyValue(t, env, adminToken, colorProp, "蓝色")

	// SPU A：多规格两条（红/蓝）；随后保留红、移除蓝，制造一条同 SPU 已软删
	// 的 SKU。
	spuA := mallCreateSPU(t, env, adminToken, map[string]any{
		"categoryId": categoryID, "name": "错误矩阵商品A", "specType": 1, "status": 1,
		"skus": []map[string]any{
			{"properties": []map[string]any{{"propertyId": colorProp, "valueId": red}},
				"price": "10.00", "stock": 5, "first": true},
			{"properties": []map[string]any{{"propertyId": colorProp, "valueId": blue}},
				"price": "20.00", "stock": 3},
		},
	})
	spuAID := int64(spuA["id"].(float64))
	detailA := stableSPUDetail(t, env, adminToken, spuAID)
	skuA1 := int64(stableSPUSKUByValueID(detailA, red)["id"].(float64))
	skuA2 := int64(stableSPUSKUByValueID(detailA, blue)["id"].(float64))
	status, api := env.Request(t, http.MethodPut, "/mall/product/spu", adminToken, map[string]any{
		"id": spuAID, "categoryId": categoryID, "name": "错误矩阵商品A", "specType": 1,
		"skus": []map[string]any{
			{"id": skuA1, "properties": []map[string]any{{"propertyId": colorProp, "valueId": red}},
				"price": "10.00", "stock": 5, "first": true},
		},
	})
	mustOK(t, "错误矩阵前置：移除蓝 SKU", status, api)
	if !skuReplaceRawSKU(t, env, skuA2).DeletedAt.Valid {
		t.Fatalf("前置：蓝 SKU 应已软删")
	}

	// SPU B（同租户其它 SPU）与租户 2 的 SPU D（跨租户）。
	spuB := mallCreateSPU(t, env, adminToken, map[string]any{
		"categoryId": categoryID, "name": "错误矩阵商品B", "specType": 0,
		"skus": []map[string]any{{"price": "30.00", "stock": 1}},
	})
	spuBID := int64(spuB["id"].(float64))
	detailB := stableSPUDetail(t, env, adminToken, spuBID)
	skuB := int64(detailB["skus"].([]any)[0].(map[string]any)["id"].(float64))

	tenant2 := createTenantByAPI(t, env, adminToken, "mall-stable-sku-t2")
	token2 := loginTenant(t, env, "admin", "123456", tenant2)
	category2 := mallCreateCategory(t, env, token2, map[string]any{"name": "跨租户分类"})
	spuD := mallCreateSPU(t, env, token2, map[string]any{
		"categoryId": category2, "name": "跨租户商品D", "specType": 0,
		"skus": []map[string]any{{"price": "40.00", "stock": 1}},
	})
	spuDID := int64(spuD["id"].(float64))
	detailD := stableSPUDetail(t, env, token2, spuDID)
	skuD := int64(detailD["skus"].([]any)[0].(map[string]any)["id"].(float64))

	invalidBody := func(skus []map[string]any) map[string]any {
		return map[string]any{
			"id": spuAID, "categoryId": categoryID, "name": "错误请求不应生效",
			"specType": 1, "skus": skus,
		}
	}
	skuItem := func(skuID int64, valueID int64) map[string]any {
		return map[string]any{
			"id": skuID,
			"properties": []map[string]any{{
				"propertyId": colorProp, "valueId": valueID,
			}},
			"price": "999.00", "stock": 999,
		}
	}

	cases := []struct {
		name     string
		body     map[string]any
		wantMsg  string
		exactMsg bool
	}{
		{"不存在 SKU ID", invalidBody([]map[string]any{skuItem(999999999, red)}), "SKU 不属于该商品", true},
		{"其它 SPU 的 SKU ID", invalidBody([]map[string]any{skuItem(skuB, red)}), "SKU 不属于该商品", true},
		{"跨租户 SKU ID", invalidBody([]map[string]any{skuItem(skuD, red)}), "SKU 不属于该商品", true},
		{"已软删 SKU ID", invalidBody([]map[string]any{skuItem(skuA2, blue)}), "SKU 不属于该商品", true},
		{"同请求重复 SKU ID", invalidBody([]map[string]any{skuItem(skuA1, red), skuItem(skuA1, blue)}), "重复", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, ap := env.Request(t, http.MethodPut, "/mall/product/spu", adminToken, tc.body)
			if st != http.StatusBadRequest || ap.Code != 400 {
				t.Fatalf("%s：HTTP %d code %d msg %q，期望 400", tc.name, st, ap.Code, ap.Msg)
			}
			if tc.exactMsg && ap.Msg != tc.wantMsg {
				t.Fatalf("%s 文案应统一为 %q，实际 %q", tc.name, tc.wantMsg, ap.Msg)
			}
			if !tc.exactMsg && !strings.Contains(ap.Msg, tc.wantMsg) {
				t.Fatalf("%s 文案应含 %q，实际 %q", tc.name, tc.wantMsg, ap.Msg)
			}
		})
	}

	// 全部失败请求不得落任何改动：SPU 名称/保留 SKU 价格库存不变，蓝 SKU 不
	// 复活，其它 SPU 与跨租户 SKU 不受影响。
	detailA = stableSPUDetail(t, env, adminToken, spuAID)
	if detailA["name"] != "错误矩阵商品A" {
		t.Fatalf("失败请求不应改 SPU 名称：%v", detailA["name"])
	}
	if skus := detailA["skus"].([]any); len(skus) != 1 {
		t.Fatalf("失败请求不应改变 SKU 集：%v", detailA)
	}
	skuA1Row := stableSPUSKUByID(detailA, skuA1)
	if skuA1Row == nil || skuA1Row["price"] != "10.00" || skuA1Row["stock"] != float64(5) {
		t.Fatalf("失败请求不应改动保留 SKU：%v", skuA1Row)
	}
	if !skuReplaceRawSKU(t, env, skuA2).DeletedAt.Valid {
		t.Fatalf("失败请求不应复活已软删 SKU")
	}
	detailB = stableSPUDetail(t, env, adminToken, spuBID)
	if detailB["name"] != "错误矩阵商品B" || stableSPUSKUByID(detailB, skuB) == nil {
		t.Fatalf("其它 SPU 不应受影响：%v", detailB)
	}
	detailD = stableSPUDetail(t, env, token2, spuDID)
	if detailD["name"] != "跨租户商品D" || stableSPUSKUByID(detailD, skuD) == nil {
		t.Fatalf("跨租户 SPU 不应受影响：%v", detailD)
	}
}

// TestIntegrationSPUUpdateDuplicateSKUIDRejectedBeforeLock 更新请求的纯校验
// （同一请求重复 SKU ID）在事务/加锁前执行：即使 SPU 主行被其它事务持锁，
// 携带重复 SKU ID 的更新也应立即 400，而不是先查库/等待主行锁后才失败。
func TestIntegrationSPUUpdateDuplicateSKUIDRejectedBeforeLock(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := env.Login(t, "admin", "123456")
	categoryID := mallCreateCategory(t, env, token, map[string]any{"name": "锁前重复校验分类"})
	colorProp := mallCreateProperty(t, env, token, "颜色")
	red := mallCreatePropertyValue(t, env, token, colorProp, "红色")
	blue := mallCreatePropertyValue(t, env, token, colorProp, "蓝色")

	spu := mallCreateSPU(t, env, token, map[string]any{
		"categoryId": categoryID, "name": "锁前重复校验商品", "specType": 1,
		"skus": []map[string]any{
			{"properties": []map[string]any{{"propertyId": colorProp, "valueId": red}},
				"price": "10.00", "stock": 5, "first": true},
			{"properties": []map[string]any{{"propertyId": colorProp, "valueId": blue}},
				"price": "20.00", "stock": 3},
		},
	})
	spuID := int64(spu["id"].(float64))
	detail := stableSPUDetail(t, env, token, spuID)
	redID := int64(stableSPUSKUByValueID(detail, red)["id"].(float64))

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

	type updateResult struct {
		status int
		code   int
		msg    string
	}
	done := make(chan updateResult, 1)
	go func() {
		status, api := env.Request(t, http.MethodPut, "/mall/product/spu", token, map[string]any{
			"id": spuID, "categoryId": categoryID, "name": "锁前重复校验商品-改", "specType": 1,
			"skus": []map[string]any{
				{"id": redID,
					"properties": []map[string]any{{"propertyId": colorProp, "valueId": red}},
					"price":      "11.00", "stock": 6, "first": true},
				{"id": redID,
					"properties": []map[string]any{{"propertyId": colorProp, "valueId": blue}},
					"price":      "12.00", "stock": 7},
			},
		})
		done <- updateResult{status: status, code: api.Code, msg: api.Msg}
	}()

	select {
	case res := <-done:
		if res.status != http.StatusBadRequest || res.code != 400 || !strings.Contains(res.msg, "重复") {
			t.Fatalf("重复 SKU ID 更新应 400 且说明重复，实际 HTTP %d code %d msg %q",
				res.status, res.code, res.msg)
		}
	case <-time.After(3 * time.Second):
		_ = lockTx.Rollback()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
		t.Fatalf("重复 SKU ID 纯校验应在加锁前失败，不应阻塞在 SPU 主行锁上")
	}

	// 失败请求不改动存量。
	detail = stableSPUDetail(t, env, token, spuID)
	if detail["name"] != "锁前重复校验商品" {
		t.Fatalf("失败更新不应改 SPU 名称：%v", detail["name"])
	}
	if skus := detail["skus"].([]any); len(skus) != 2 {
		t.Fatalf("失败更新不应改变 SKU 集：%v", detail)
	}
}

// TestIntegrationSPUStableSKUIDSingleSpecUpdate 单规格 SPU 同样携带 SKU ID
// 原地更新并保留行 ID（前端单规格与多规格一致携带 ID）。
func TestIntegrationSPUStableSKUIDSingleSpecUpdate(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := env.Login(t, "admin", "123456")
	categoryID := mallCreateCategory(t, env, token, map[string]any{"name": "单规格稳定分类"})

	spu := mallCreateSPU(t, env, token, map[string]any{
		"categoryId": categoryID, "name": "单规格稳定商品", "specType": 0,
		"skus": []map[string]any{{"price": "10.00", "stock": 5}},
	})
	spuID := int64(spu["id"].(float64))
	detail := stableSPUDetail(t, env, token, spuID)
	skuID := int64(detail["skus"].([]any)[0].(map[string]any)["id"].(float64))

	status, api := env.Request(t, http.MethodPut, "/mall/product/spu", token, map[string]any{
		"id": spuID, "categoryId": categoryID, "name": "单规格稳定商品-改", "specType": 0,
		"skus": []map[string]any{{"id": skuID, "price": "11.00", "stock": 7}},
	})
	mustOK(t, "单规格稳定 SKU ID 更新", status, api)

	detail = stableSPUDetail(t, env, token, spuID)
	sku := stableSPUSKUByID(detail, skuID)
	if sku == nil {
		t.Fatalf("单规格更新应保留原 SKU 行 ID %d：%v", skuID, detail)
	}
	if sku["price"] != "11.00" || sku["stock"] != float64(7) {
		t.Fatalf("单规格保留 SKU 应按提交值更新：%v", sku)
	}
	row := skuReplaceRawSKU(t, env, skuID)
	if row.DeletedAt.Valid || row.Stock != 7 {
		t.Fatalf("单规格 SKU 行应未删且库存 7：deleted=%v stock=%d", row.DeletedAt.Valid, row.Stock)
	}
}

// TestIntegrationSPUStableSKUIDLegacyFullReplace 全部 SKU 都不带 ID（显式
// id=0 或缺省）的更新继续走旧式全量替换：软删全部旧 SKU 后新建，既有调用方
// 与集成测试保持兼容。
func TestIntegrationSPUStableSKUIDLegacyFullReplace(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := env.Login(t, "admin", "123456")
	categoryID := mallCreateCategory(t, env, token, map[string]any{"name": "旧式替换分类"})

	spu := mallCreateSPU(t, env, token, map[string]any{
		"categoryId": categoryID, "name": "旧式替换商品", "specType": 0,
		"skus": []map[string]any{{"id": 0, "price": "10.00", "stock": 5}},
	})
	spuID := int64(spu["id"].(float64))
	detail := stableSPUDetail(t, env, token, spuID)
	oldSKU := detail["skus"].([]any)[0].(map[string]any)
	oldID := int64(oldSKU["id"].(float64))
	if oldSKU["price"] != "10.00" || oldSKU["stock"] != float64(5) {
		t.Fatalf("创建后 SKU 字段不符：%v", oldSKU)
	}

	status, api := env.Request(t, http.MethodPut, "/mall/product/spu", token, map[string]any{
		"id": spuID, "categoryId": categoryID, "name": "旧式替换商品-改", "specType": 0,
		"skus": []map[string]any{{"id": 0, "price": "12.00", "stock": 8}},
	})
	mustOK(t, "旧式全量替换更新", status, api)

	detail = stableSPUDetail(t, env, token, spuID)
	skus := detail["skus"].([]any)
	if len(skus) != 1 {
		t.Fatalf("旧式替换后应恰 1 条 SKU：%v", detail)
	}
	newSKU := skus[0].(map[string]any)
	newID := int64(newSKU["id"].(float64))
	if newID == oldID {
		t.Fatalf("全量替换应新建 SKU 行（新 ID），实际沿用旧 ID %d", oldID)
	}
	if newSKU["price"] != "12.00" || newSKU["stock"] != float64(8) {
		t.Fatalf("新 SKU 字段应按提交值落库：%v", newSKU)
	}
	oldRow := skuReplaceRawSKU(t, env, oldID)
	if !oldRow.DeletedAt.Valid {
		t.Fatalf("旧式全量替换应软删旧 SKU 行")
	}
	newRow := skuReplaceRawSKU(t, env, newID)
	if newRow.DeletedAt.Valid || newRow.Stock != 8 {
		t.Fatalf("新 SKU 行应未删且库存 8：deleted=%v stock=%d", newRow.DeletedAt.Valid, newRow.Stock)
	}
}

// stableSaleableTwoSKU 是回补测试的商品夹具：上架多规格 SPU（红/蓝两条 SKU）。
type stableSaleableTwoSKU struct {
	spuID, categoryID    int64
	colorProp, red, blue int64
	redSKU, blueSKU      int64
}

// stableCreateSaleableTwoSKU 建上架多规格 SPU（红/蓝两条 SKU，库存均为 stock）。
func stableCreateSaleableTwoSKU(t *testing.T, env *testutil.IntegrationEnv, adminToken, name string, stock int) stableSaleableTwoSKU {
	t.Helper()
	categoryID := mallCreateCategory(t, env, adminToken, map[string]any{"name": name + "-分类"})
	colorProp := mallCreateProperty(t, env, adminToken, "颜色")
	red := mallCreatePropertyValue(t, env, adminToken, colorProp, "红色")
	blue := mallCreatePropertyValue(t, env, adminToken, colorProp, "蓝色")
	spu := mallCreateSPU(t, env, adminToken, map[string]any{
		"categoryId": categoryID, "name": name, "specType": 1, "status": 1,
		"skus": []map[string]any{
			{"properties": []map[string]any{{"propertyId": colorProp, "valueId": red}},
				"price": "5.00", "stock": stock, "first": true},
			{"properties": []map[string]any{{"propertyId": colorProp, "valueId": blue}},
				"price": "6.00", "stock": stock},
		},
	})
	spuID := int64(spu["id"].(float64))
	detail := stableSPUDetail(t, env, adminToken, spuID)
	redSKU := int64(stableSPUSKUByValueID(detail, red)["id"].(float64))
	blueSKU := int64(stableSPUSKUByValueID(detail, blue)["id"].(float64))
	return stableSaleableTwoSKU{
		spuID: spuID, categoryID: categoryID, colorProp: colorProp, red: red, blue: blue,
		redSKU: redSKU, blueSKU: blueSKU,
	}
}

// stableUpdateKeepRedRemoveBlue 增量更新：保留红 SKU（库存改为 20）、移除蓝
// SKU（不提交）——蓝 SKU 被软删但在途订单仍引用旧行。
func stableUpdateKeepRedRemoveBlue(t *testing.T, env *testutil.IntegrationEnv, adminToken string, f stableSaleableTwoSKU, name string) {
	t.Helper()
	status, api := env.Request(t, http.MethodPut, "/mall/product/spu", adminToken, map[string]any{
		"id": f.spuID, "categoryId": f.categoryID, "name": name, "specType": 1,
		"skus": []map[string]any{
			{"id": f.redSKU,
				"properties": []map[string]any{{"propertyId": f.colorProp, "valueId": f.red}},
				"price":      "5.00", "stock": 20, "first": true},
		},
	})
	mustOK(t, "增量更新（保留红/移除蓝）", status, api)
	redRow := skuReplaceRawSKU(t, env, f.redSKU)
	blueRow := skuReplaceRawSKU(t, env, f.blueSKU)
	if redRow.DeletedAt.Valid || redRow.Stock != 20 {
		t.Fatalf("保留红 SKU 应更新为库存 20 且未删：deleted=%v stock=%d", redRow.DeletedAt.Valid, redRow.Stock)
	}
	if !blueRow.DeletedAt.Valid {
		t.Fatalf("移除的蓝 SKU 应被软删")
	}
}

// TestIntegrationTradeCancelAfterStableSKUUpdate 取消待支付订单回补 × 稳定 SKU
// ID：保留 SKU 回补同一可售行；已软删旧 SKU 回补落旧行、不复活销售。
func TestIntegrationTradeCancelAfterStableSKUUpdate(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	f := stableCreateSaleableTwoSKU(t, env, adminToken, "稳定回补取消商品", 10)
	memberID := tradeAdminCreateMember(t, env, adminToken, "13897003001")
	addressID := tradeInsertAddress(t, env, memberID, "稳定回补取消用户")
	memberToken := tradeMemberToken(t, env, memberID)

	// 下单：红 2 件 + 蓝 3 件（同一订单两条订单项）。
	tradeAddCart(t, env, memberToken, f.redSKU, 2)
	tradeAddCart(t, env, memberToken, f.blueSKU, 3)
	order := tradeCreateOrder(t, env, memberToken, addressID, "")
	orderID := int64(order["id"].(float64))
	if got := skuReplaceRawSKU(t, env, f.redSKU).Stock; got != 8 {
		t.Fatalf("下单后红 SKU 库存应为 8，实际 %d", got)
	}
	if got := skuReplaceRawSKU(t, env, f.blueSKU).Stock; got != 7 {
		t.Fatalf("下单后蓝 SKU 库存应为 7，实际 %d", got)
	}

	// 增量更新：保留红（库存改 20）、移除蓝（软删，库存保持 7）。
	stableUpdateKeepRedRemoveBlue(t, env, adminToken, f, "稳定回补取消商品-改")

	// C 端取消：按订单项 SKU ID 回补。
	status, api := env.Request(t, http.MethodPost, "/mall/app/trade/order/"+itoa(orderID)+"/cancel",
		memberToken, map[string]any{"reason": "不想要了"})
	mustOK(t, "取消订单（稳定 SKU 回补）", status, api)
	assertTradeOrderStatus(t, env, memberToken, orderID, mallmodel.TradeOrderStatusCanceled, "取消后订单")

	redRow := skuReplaceRawSKU(t, env, f.redSKU)
	if redRow.DeletedAt.Valid || redRow.Stock != 22 {
		t.Fatalf("保留 SKU 应回补到同一可售行（20+2=22），实际 deleted=%v stock=%d", redRow.DeletedAt.Valid, redRow.Stock)
	}
	blueRow := skuReplaceRawSKU(t, env, f.blueSKU)
	if !blueRow.DeletedAt.Valid {
		t.Fatalf("已移除 SKU 回补后不应复活（deleted_at 必须保持）")
	}
	if blueRow.Stock != 10 {
		t.Fatalf("软删旧 SKU 应回补落旧行（7+3=10），实际 stock=%d", blueRow.Stock)
	}
	detail := stableSPUDetail(t, env, adminToken, f.spuID)
	if got := stableSPUSKUByID(detail, f.redSKU); got == nil || got["stock"] != float64(22) {
		t.Fatalf("详情应含保留 SKU 且库存为回补后的 22：%v", detail)
	}
	if stableSPUSKUByID(detail, f.blueSKU) != nil {
		t.Fatalf("已移除 SKU 回补后仍不应可售/出现在详情：%v", detail)
	}
	// 售卖边界：保留 SKU 可继续加购；软删旧行即使库存已回补也不可售。
	status, api = env.Request(t, http.MethodPost, "/mall/app/cart", memberToken, map[string]any{"skuId": f.redSKU, "count": 1})
	mustOK(t, "回补后保留 SKU 加购", status, api)
	status, api = env.Request(t, http.MethodPost, "/mall/app/cart", memberToken, map[string]any{"skuId": f.blueSKU, "count": 1})
	if status != http.StatusNotFound || api.Code != 404 {
		t.Fatalf("回补后软删旧 SKU 加购：HTTP %d code %d msg %q，期望 404", status, api.Code, api.Msg)
	}
}

// TestIntegrationTradeTimeoutAfterStableSKUUpdate 超时关单回补 × 稳定 SKU ID：
// 保留 SKU 回补同一可售行；已软删旧 SKU 回补落旧行、不复活销售。
func TestIntegrationTradeTimeoutAfterStableSKUUpdate(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	env.App.Scheduler.Stop()
	adminToken := env.Login(t, "admin", "123456")
	f := stableCreateSaleableTwoSKU(t, env, adminToken, "稳定回补超时商品", 10)
	memberID := tradeAdminCreateMember(t, env, adminToken, "13897003002")
	addressID := tradeInsertAddress(t, env, memberID, "稳定回补超时用户")
	memberToken := tradeMemberToken(t, env, memberID)

	// 下单：红 2 件 + 蓝 3 件。
	tradeAddCart(t, env, memberToken, f.redSKU, 2)
	tradeAddCart(t, env, memberToken, f.blueSKU, 3)
	order := tradeCreateOrder(t, env, memberToken, addressID, "")
	orderID := int64(order["id"].(float64))

	// 增量更新：保留红（库存改 20）、移除蓝（软删，库存保持 7）。
	stableUpdateKeepRedRemoveBlue(t, env, adminToken, f, "稳定回补超时商品-改")

	// 拨钟跨 15 分钟阈值直调超时关单 job。
	dial := time.Now().Add(16 * time.Minute)
	prev := mallservice.SetBusinessClock(func() time.Time { return dial })
	t.Cleanup(func() { mallservice.SetBusinessClock(prev) })
	env.App.Scheduler.Execute(inframodel.Job{TenantID: 1, HandlerName: mallservice.OrderTimeoutCloseJobHandlerName})
	mallservice.SetBusinessClock(prev)

	assertTradeOrderStatus(t, env, memberToken, orderID, mallmodel.TradeOrderStatusClosed, "超时关单（稳定 SKU）")
	redRow := skuReplaceRawSKU(t, env, f.redSKU)
	if redRow.DeletedAt.Valid || redRow.Stock != 22 {
		t.Fatalf("保留 SKU 应回补到同一可售行（20+2=22），实际 deleted=%v stock=%d", redRow.DeletedAt.Valid, redRow.Stock)
	}
	blueRow := skuReplaceRawSKU(t, env, f.blueSKU)
	if !blueRow.DeletedAt.Valid {
		t.Fatalf("已移除 SKU 关单回补后不应复活")
	}
	if blueRow.Stock != 10 {
		t.Fatalf("软删旧 SKU 应回补落旧行（7+3=10），实际 stock=%d", blueRow.Stock)
	}
	status, api := env.Request(t, http.MethodPost, "/mall/app/cart", memberToken, map[string]any{"skuId": f.blueSKU, "count": 1})
	if status != http.StatusNotFound || api.Code != 404 {
		t.Fatalf("超时回补后软删旧 SKU 加购：HTTP %d code %d msg %q，期望 404", status, api.Code, api.Msg)
	}
	status, api = env.Request(t, http.MethodPost, "/mall/app/cart", memberToken, map[string]any{"skuId": f.redSKU, "count": 1})
	mustOK(t, "超时回补后保留 SKU 加购", status, api)
}
