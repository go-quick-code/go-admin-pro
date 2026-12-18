//go:build integration

// mall 批量 ID 查询分块集成测试（issue #190，规格 §4）：真实 MySQL 上以超过
// 500 个 ID 跨块调用全部 6 个按 ID 批量查询（会员等级/商品分类/品牌/会员/
// SKU/SPU），验证：
//   - 跨块合并结果与单次 IN 查询基线一致（同一期望集合）；
//   - 每块保持租户插件作用域（混入第二租户 ID 不返回，第二租户视角只见自己）；
//   - 每块保持软删过滤（混入已软删 ID 不返回，缺失 ID 忽略）；
//   - 空 ID 集合直接返回空。
//
// 分块边界（0/1/500/501/1001）与空集合不触发查询回调由 repository 纯规则
// 单测覆盖；本文件只锁真实数据库上的查询语义。
package mall_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"gorm.io/gorm"

	mallmodel "github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	mallrepo "github.com/go-quick-code/go-admin-pro/internal/module/mall/repository"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/money"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/tenant"
	"github.com/go-quick-code/go-admin-pro/internal/testutil"
)

// batchChunkFixtureCount 是第一租户每表造行数（>500，跨两块）。
const batchChunkFixtureCount = 501

// batchCreateRows 批量写入测试行（覆盖租户插件自动回填 tenant_id 与审计列）；
// 写入后行切片内的 ID 由数据库回填。
func batchCreateRows[T any](t *testing.T, db *gorm.DB, rows *[]T) {
	t.Helper()
	if err := db.CreateInBatches(rows, 100).Error; err != nil {
		t.Fatalf("批量写入测试数据: %v", err)
	}
}

// batchRowIDs 提取行 ID 列表。
func batchRowIDs[T any](rows []T, idOf func(T) int64) []int64 {
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, idOf(row))
	}
	return ids
}

// batchAssertIDs 断言返回 ID 集合与期望完全一致（无缺失、无多余、无重复）。
func batchAssertIDs(t *testing.T, phase string, got, want []int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s：返回 %d 行，期望 %d 行", phase, len(got), len(want))
	}
	wantSet := make(map[int64]bool, len(want))
	for _, id := range want {
		wantSet[id] = true
	}
	seen := make(map[int64]bool, len(got))
	for _, id := range got {
		if !wantSet[id] {
			t.Fatalf("%s：返回了不应返回的 ID %d（软删/跨租户/不存在行应被过滤）", phase, id)
		}
		if seen[id] {
			t.Fatalf("%s：返回重复 ID %d", phase, id)
		}
		seen[id] = true
	}
}

// batchQueryIDs 组装跨块查询 ID：第一租户全部行（含已软删）> 500 个，再混入
// 第二租户两个 ID 与两个不存在的 ID，共 505 个（跨 500 边界两块）。
func batchQueryIDs(tenantIDs, otherTenantIDs []int64) []int64 {
	ids := make([]int64, 0, len(tenantIDs)+len(otherTenantIDs)+2)
	ids = append(ids, tenantIDs...)
	ids = append(ids, otherTenantIDs...)
	ids = append(ids, 999999991, 999999992)
	return ids
}

// batchVerifyChunkedQuery 对单个按 ID 批量查询做完整跨块语义验证：
//  1. 第一租户视角返回恰好未软删的第一租户行（与期望集合一致）；
//  2. 与单次 IN 查询（未分块基线）结果一致；
//  3. 第二租户视角只返回自己的行（租户插件作用域在每块生效）；
//  4. 空 ID 集合直接返回空。
func batchVerifyChunkedQuery[T any](
	t *testing.T,
	env *testutil.IntegrationEnv,
	ctx, otherCtx context.Context,
	query func(context.Context, []int64) ([]T, error),
	idOf func(T) int64,
	queryIDs, wantIDs, otherWantIDs []int64,
) {
	t.Helper()
	got, err := query(ctx, queryIDs)
	if err != nil {
		t.Fatalf("跨块批量查询失败: %v", err)
	}
	batchAssertIDs(t, "分块查询（租户 1）", batchRowIDs(got, idOf), wantIDs)

	var baseline []T
	if err := env.DB.WithContext(ctx).Where("id IN ?", queryIDs).Find(&baseline).Error; err != nil {
		t.Fatalf("单次 IN 查询基线失败: %v", err)
	}
	batchAssertIDs(t, "单次查询基线（租户 1）", batchRowIDs(baseline, idOf), wantIDs)

	otherGoal, err := query(otherCtx, queryIDs)
	if err != nil {
		t.Fatalf("跨块批量查询（租户 2）失败: %v", err)
	}
	batchAssertIDs(t, "分块查询（租户 2）", batchRowIDs(otherGoal, idOf), otherWantIDs)

	empty, err := query(ctx, nil)
	if err != nil {
		t.Fatalf("空 ID 集合查询不应报错: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("空 ID 集合应返回空结果，实际 %d 行", len(empty))
	}
}

// TestIntegrationBatchIDsChunkedQueries 覆盖全部 6 个按 ID 批量查询的跨块
// 查询（真实 MySQL）。
func TestIntegrationBatchIDsChunkedQueries(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	repo := mallrepo.New(env.DB)
	ctx := tenant.WithTenantID(context.Background(), tenant.DefaultID)
	otherCtx := tenant.WithTenantID(context.Background(), 2)

	t.Run("会员等级", func(t *testing.T) {
		rows := make([]mallmodel.MemberLevel, 0, batchChunkFixtureCount)
		for i := 1; i <= batchChunkFixtureCount; i++ {
			rows = append(rows, mallmodel.MemberLevel{
				Name:   fmt.Sprintf("批量等级-%03d", i),
				Level:  10000 + i,
				Status: mallmodel.StatusEnable,
			})
		}
		batchCreateRows(t, env.DB.WithContext(ctx), &rows)
		otherRows := []mallmodel.MemberLevel{
			{Name: "他租户等级-1", Level: 20001, Status: mallmodel.StatusEnable},
			{Name: "他租户等级-2", Level: 20002, Status: mallmodel.StatusEnable},
		}
		batchCreateRows(t, env.DB.WithContext(otherCtx), &otherRows)
		if err := env.DB.WithContext(ctx).Delete(&mallmodel.MemberLevel{}, rows[0].ID).Error; err != nil {
			t.Fatalf("软删等级: %v", err)
		}
		tenantIDs := batchRowIDs(rows, func(r mallmodel.MemberLevel) int64 { return r.ID })
		otherIDs := batchRowIDs(otherRows, func(r mallmodel.MemberLevel) int64 { return r.ID })
		batchVerifyChunkedQuery(t, env, ctx, otherCtx,
			func(ctx context.Context, ids []int64) ([]mallmodel.MemberLevel, error) {
				return repo.ListLevelsByIDs(ctx, ids)
			},
			func(r mallmodel.MemberLevel) int64 { return r.ID },
			batchQueryIDs(tenantIDs, otherIDs), tenantIDs[1:], otherIDs)
	})

	t.Run("商品分类", func(t *testing.T) {
		rows := make([]mallmodel.ProductCategory, 0, batchChunkFixtureCount)
		for i := 1; i <= batchChunkFixtureCount; i++ {
			rows = append(rows, mallmodel.ProductCategory{
				ParentID: 0,
				Name:     fmt.Sprintf("批量分类-%03d", i),
			})
		}
		batchCreateRows(t, env.DB.WithContext(ctx), &rows)
		otherRows := []mallmodel.ProductCategory{
			{Name: "他租户分类-1"},
			{Name: "他租户分类-2"},
		}
		batchCreateRows(t, env.DB.WithContext(otherCtx), &otherRows)
		if err := env.DB.WithContext(ctx).Delete(&mallmodel.ProductCategory{}, rows[0].ID).Error; err != nil {
			t.Fatalf("软删分类: %v", err)
		}
		tenantIDs := batchRowIDs(rows, func(r mallmodel.ProductCategory) int64 { return r.ID })
		otherIDs := batchRowIDs(otherRows, func(r mallmodel.ProductCategory) int64 { return r.ID })
		batchVerifyChunkedQuery(t, env, ctx, otherCtx,
			func(ctx context.Context, ids []int64) ([]mallmodel.ProductCategory, error) {
				return repo.ListCategoriesByIDs(ctx, ids)
			},
			func(r mallmodel.ProductCategory) int64 { return r.ID },
			batchQueryIDs(tenantIDs, otherIDs), tenantIDs[1:], otherIDs)
	})

	t.Run("商品品牌", func(t *testing.T) {
		rows := make([]mallmodel.ProductBrand, 0, batchChunkFixtureCount)
		for i := 1; i <= batchChunkFixtureCount; i++ {
			rows = append(rows, mallmodel.ProductBrand{Name: fmt.Sprintf("批量品牌-%03d", i)})
		}
		batchCreateRows(t, env.DB.WithContext(ctx), &rows)
		otherRows := []mallmodel.ProductBrand{
			{Name: "他租户品牌-1"},
			{Name: "他租户品牌-2"},
		}
		batchCreateRows(t, env.DB.WithContext(otherCtx), &otherRows)
		if err := env.DB.WithContext(ctx).Delete(&mallmodel.ProductBrand{}, rows[0].ID).Error; err != nil {
			t.Fatalf("软删品牌: %v", err)
		}
		tenantIDs := batchRowIDs(rows, func(r mallmodel.ProductBrand) int64 { return r.ID })
		otherIDs := batchRowIDs(otherRows, func(r mallmodel.ProductBrand) int64 { return r.ID })
		batchVerifyChunkedQuery(t, env, ctx, otherCtx,
			func(ctx context.Context, ids []int64) ([]mallmodel.ProductBrand, error) {
				return repo.ListBrandsByIDs(ctx, ids)
			},
			func(r mallmodel.ProductBrand) int64 { return r.ID },
			batchQueryIDs(tenantIDs, otherIDs), tenantIDs[1:], otherIDs)
	})

	t.Run("会员", func(t *testing.T) {
		rows := make([]mallmodel.MemberUser, 0, batchChunkFixtureCount)
		for i := 1; i <= batchChunkFixtureCount; i++ {
			rows = append(rows, mallmodel.MemberUser{
				Mobile:   fmt.Sprintf("136%08d", i),
				Nickname: fmt.Sprintf("批量会员-%03d", i),
				Status:   mallmodel.StatusEnable,
			})
		}
		batchCreateRows(t, env.DB.WithContext(ctx), &rows)
		otherRows := []mallmodel.MemberUser{
			{Mobile: "13700000001", Nickname: "他租户会员-1", Status: mallmodel.StatusEnable},
			{Mobile: "13700000002", Nickname: "他租户会员-2", Status: mallmodel.StatusEnable},
		}
		batchCreateRows(t, env.DB.WithContext(otherCtx), &otherRows)
		if err := env.DB.WithContext(ctx).Delete(&mallmodel.MemberUser{}, rows[0].ID).Error; err != nil {
			t.Fatalf("软删会员: %v", err)
		}
		tenantIDs := batchRowIDs(rows, func(r mallmodel.MemberUser) int64 { return r.ID })
		otherIDs := batchRowIDs(otherRows, func(r mallmodel.MemberUser) int64 { return r.ID })
		batchVerifyChunkedQuery(t, env, ctx, otherCtx,
			func(ctx context.Context, ids []int64) ([]mallmodel.MemberUser, error) {
				return repo.ListMembersByIDs(ctx, ids)
			},
			func(r mallmodel.MemberUser) int64 { return r.ID },
			batchQueryIDs(tenantIDs, otherIDs), tenantIDs[1:], otherIDs)
	})

	t.Run("SKU", func(t *testing.T) {
		rows := make([]mallmodel.ProductSKU, 0, batchChunkFixtureCount)
		price := money.FromCents(100)
		for i := 1; i <= batchChunkFixtureCount; i++ {
			rows = append(rows, mallmodel.ProductSKU{
				SPUID:      0,
				Properties: json.RawMessage("[]"),
				Price:      price,
				Stock:      i,
			})
		}
		batchCreateRows(t, env.DB.WithContext(ctx), &rows)
		otherRows := []mallmodel.ProductSKU{
			{SPUID: 0, Properties: json.RawMessage("[]"), Price: price, Stock: 1},
			{SPUID: 0, Properties: json.RawMessage("[]"), Price: price, Stock: 2},
		}
		batchCreateRows(t, env.DB.WithContext(otherCtx), &otherRows)
		if err := env.DB.WithContext(ctx).Delete(&mallmodel.ProductSKU{}, rows[0].ID).Error; err != nil {
			t.Fatalf("软删 SKU: %v", err)
		}
		tenantIDs := batchRowIDs(rows, func(r mallmodel.ProductSKU) int64 { return r.ID })
		otherIDs := batchRowIDs(otherRows, func(r mallmodel.ProductSKU) int64 { return r.ID })
		batchVerifyChunkedQuery(t, env, ctx, otherCtx,
			func(ctx context.Context, ids []int64) ([]mallmodel.ProductSKU, error) {
				return repo.ListSKUsByIDs(ctx, ids)
			},
			func(r mallmodel.ProductSKU) int64 { return r.ID },
			batchQueryIDs(tenantIDs, otherIDs), tenantIDs[1:], otherIDs)
	})

	t.Run("SPU", func(t *testing.T) {
		rows := make([]mallmodel.ProductSPU, 0, batchChunkFixtureCount)
		for i := 1; i <= batchChunkFixtureCount; i++ {
			rows = append(rows, mallmodel.ProductSPU{
				CategoryID:    0,
				Name:          fmt.Sprintf("批量SPU-%03d", i),
				SliderPicURLs: json.RawMessage("[]"),
				SpecType:      mallmodel.ProductSpecTypeSingle,
				Status:        mallmodel.ProductSPUStatusOn,
			})
		}
		batchCreateRows(t, env.DB.WithContext(ctx), &rows)
		otherRows := []mallmodel.ProductSPU{
			{CategoryID: 0, Name: "他租户SPU-1", SliderPicURLs: json.RawMessage("[]")},
			{CategoryID: 0, Name: "他租户SPU-2", SliderPicURLs: json.RawMessage("[]")},
		}
		batchCreateRows(t, env.DB.WithContext(otherCtx), &otherRows)
		if err := env.DB.WithContext(ctx).Delete(&mallmodel.ProductSPU{}, rows[0].ID).Error; err != nil {
			t.Fatalf("软删 SPU: %v", err)
		}
		tenantIDs := batchRowIDs(rows, func(r mallmodel.ProductSPU) int64 { return r.ID })
		otherIDs := batchRowIDs(otherRows, func(r mallmodel.ProductSPU) int64 { return r.ID })
		batchVerifyChunkedQuery(t, env, ctx, otherCtx,
			func(ctx context.Context, ids []int64) ([]mallmodel.ProductSPU, error) {
				return repo.ListSPUsByIDs(ctx, ids)
			},
			func(r mallmodel.ProductSPU) int64 { return r.ID },
			batchQueryIDs(tenantIDs, otherIDs), tenantIDs[1:], otherIDs)
	})
}
