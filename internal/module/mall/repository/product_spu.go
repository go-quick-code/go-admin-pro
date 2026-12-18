package repository

import (
	"context"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/web"
)

// product_spu.go 是商品域 SPU/SKU 的数据访问原语与查询（issue #177）。
//
// 两表全部租户级（插件自动隔离）；SPU 删除是软删，唯一键 UNIQUE(tenant_id,
// name) 不含 deleted_at（照 member_level 先例：软删行保持占位，同名不可
// 重建）。SKU 无独立删除端点：SPU 创建/更新（稳定 SKU ID 增量保存或旧式
// 全量替换）与删除（级联软删）事务内收口。引用计数（分类/品牌被 SPU 引用、
// SPU 被订单引用）是删除守卫的查询点：软删 SPU 不算引用（gorm 零值条件自动
// 过滤）；CountOrdersBySPU 在 T6 trade_order 落地前恒返 0（照 T3
// countSPUsByCategory 预留谓词模式，表随 T6 建后接线真实计数）。

// ---------- 商品 SPU ----------

// SPUFilter 是 SPU 分页查询条件（管理端，spec §4：分类/品牌/状态/关键词过滤）。
type SPUFilter struct {
	Name       string
	CategoryID int64
	BrandID    int64
	Status     *int8
}

// FindSPUByID 按 ID 查 SPU：未找到返回 (nil, nil)。
func (r *Repository) FindSPUByID(ctx context.Context, id int64) (*model.ProductSPU, error) {
	var row model.ProductSPU
	err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if err != nil {
		if notFound(err) == nil {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

// LockSPUForUpdate 事务内对 SPU 主行加排他锁并复核存在且未软删
// （SELECT ... FOR UPDATE；租户插件自动追加 tenant_id，gorm 软删条件排除已
// 软删行）。更新/删除 SPU 的写路径先持有该锁再做 SKU 行变更，串行化并发删
// 除与保存，防止在已软删 SPU 下产生孤儿 SKU。未找到（不存在/跨租户/已软删）
// 返回 (false, nil)。
func (r *Repository) LockSPUForUpdate(ctx context.Context, id int64) (bool, error) {
	var row model.ProductSPU
	err := r.db.WithContext(ctx).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("id").
		First(&row, "id = ?", id).Error
	if err != nil {
		if notFound(err) == nil {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// spuQuery 组装 SPU 筛选查询。
func (r *Repository) spuQuery(ctx context.Context, f SPUFilter) *gorm.DB {
	q := r.db.WithContext(ctx).Model(&model.ProductSPU{})
	if f.Name != "" {
		q = q.Where("name LIKE ?", "%"+f.Name+"%")
	}
	if f.CategoryID > 0 {
		q = q.Where("category_id = ?", f.CategoryID)
	}
	if f.BrandID > 0 {
		q = q.Where("brand_id = ?", f.BrandID)
	}
	if f.Status != nil {
		q = q.Where("status = ?", *f.Status)
	}
	return q
}

// ListSPUs 分页查询 SPU（id DESC 的 append 次序）。
func (r *Repository) ListSPUs(ctx context.Context, f SPUFilter, page web.PageQuery) ([]model.ProductSPU, int64, error) {
	q := r.spuQuery(ctx, f)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var list []model.ProductSPU
	if err := q.Order("id DESC").Offset(page.Offset()).Limit(page.PageSize).Find(&list).Error; err != nil {
		return nil, 0, err
	}
	return list, total, nil
}

// CreateSPU 创建 SPU（SKU 批量落库与 SPU 同事务，见 service 层）。
// 撞 UNIQUE(tenant_id, name) 返回规整后的 ErrDuplicatedKey（service 层翻译 409）。
func (r *Repository) CreateSPU(ctx context.Context, row *model.ProductSPU) error {
	return wrapDuplicateEntry(r.db.WithContext(ctx).Create(row).Error)
}

// UpdateSPUFields 按列更新 SPU（列白名单在 service 层组装）。改名撞唯一键
// 返回 ErrDuplicatedKey。
func (r *Repository) UpdateSPUFields(ctx context.Context, id int64, fields map[string]any) error {
	return wrapDuplicateEntry(r.db.WithContext(ctx).Model(&model.ProductSPU{}).Where("id = ?", id).Updates(fields).Error)
}

// DeleteSPU 软删 SPU（删除守卫在 service 层：被订单引用禁删；SKU 级联软删
// 同事务收口）。
func (r *Repository) DeleteSPU(ctx context.Context, id int64) error {
	return r.db.WithContext(ctx).Delete(&model.ProductSPU{}, "id = ?", id).Error
}

// CountSPUsByCategory 统计引用该分类的未删 SPU 数（分类删除守卫第二谓词的
// 查询点；软删 SPU 不算——分类删除后软删商品不随之复活引用语义）。
func (r *Repository) CountSPUsByCategory(ctx context.Context, categoryID int64) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&model.ProductSPU{}).
		Where("category_id = ?", categoryID).
		Count(&count).Error
	return count, err
}

// CountSPUsByBrand 统计引用该品牌的未删 SPU 数（品牌删除守卫的查询点；
// 软删 SPU 不算，同 CountSPUsByCategory 口径）。
func (r *Repository) CountSPUsByBrand(ctx context.Context, brandID int64) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&model.ProductSPU{}).
		Where("brand_id = ?", brandID).
		Count(&count).Error
	return count, err
}

// CountOrdersBySPU 统计引用该 SPU 的订单项数（SPU 删除守卫的查询点）。
// T6（issue #179）trade_order_item 落地后接线真实计数：订单项是成交快照
// （随订单存续，不可删），引用永久——软删 SPU 不算引用（gorm 零值条件自动
// 过滤）与分类/品牌守卫同口径；被引用 SPU 禁删 409 在 service 层翻译。
func (r *Repository) CountOrdersBySPU(ctx context.Context, spuID int64) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&model.TradeOrderItem{}).
		Where("spu_id = ?", spuID).
		Count(&count).Error
	return count, err
}

// ---------- 商品 SKU ----------

// ListSKUsBySPU 查询 SPU 的全部 SKU（first DESC, id ASC——主 SKU 恒在首位，
// 其余按创建序稳定展示）。
func (r *Repository) ListSKUsBySPU(ctx context.Context, spuID int64) ([]model.ProductSKU, error) {
	var list []model.ProductSKU
	err := r.db.WithContext(ctx).
		Where("spu_id = ?", spuID).
		Order("first DESC, id ASC").Find(&list).Error
	return list, err
}

// CreateSKUs 批量创建 SKU（SPU 创建/更新的同事务落库，service 层调用）。
func (r *Repository) CreateSKUs(ctx context.Context, rows []model.ProductSKU) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Create(&rows).Error
}

// UpdateSKUFields 按列更新 SPU 名下指定 SKU（issue #191 稳定 SKU ID 增量保存：
// 携带现存 SKU ID 的提交项原地更新并保留行 ID）。WHERE 带 spu_id 谓词兜底
// 归属；租户插件自动追加 tenant_id，gorm 软删条件排除已软删行。
func (r *Repository) UpdateSKUFields(ctx context.Context, spuID, id int64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.ProductSKU{}).
		Where("id = ? AND spu_id = ?", id, spuID).Updates(fields).Error
}

// DeleteSKUsBySPU 软删 SPU 名下全部未删 SKU（SPU 旧式全量替换 SKU 集与 SPU
// 删除级联，service 层事务内调用；gorm 软删自动补 deleted_at）。
func (r *Repository) DeleteSKUsBySPU(ctx context.Context, spuID int64) error {
	return r.db.WithContext(ctx).Delete(&model.ProductSKU{}, "spu_id = ?", spuID).Error
}

// DeleteSKUsByIDs 软删 SPU 名下指定 SKU（issue #191 稳定 SKU ID 增量保存：
// 未出现在本次提交中的现存 SKU 无条件软删；空 ID 集直接返回）。
func (r *Repository) DeleteSKUsByIDs(ctx context.Context, spuID int64, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).
		Where("spu_id = ? AND id IN ?", spuID, ids).
		Delete(&model.ProductSKU{}).Error
}

// ListSKUsByIDs 按 ID 批量查 SKU（下单/加购校验：成交快照取现值；租户插件
// 隔离，缺失/跨租户 ID 由 service 层对账；按 500 分块，空集合不查询）。
func (r *Repository) ListSKUsByIDs(ctx context.Context, ids []int64) ([]model.ProductSKU, error) {
	return QueryByIDChunks(ids, func(chunk []int64) ([]model.ProductSKU, error) {
		var list []model.ProductSKU
		err := r.db.WithContext(ctx).Where("id IN ?", chunk).Find(&list).Error
		return list, err
	})
}

// ListSPUsByIDs 按 ID 批量查 SPU（下单校验全部上架 + 快照取名；租户插件
// 隔离，缺失/跨租户 ID 由 service 层对账；按 500 分块）。
func (r *Repository) ListSPUsByIDs(ctx context.Context, ids []int64) ([]model.ProductSPU, error) {
	return QueryByIDChunks(ids, func(chunk []int64) ([]model.ProductSPU, error) {
		var list []model.ProductSPU
		err := r.db.WithContext(ctx).Where("id IN ?", chunk).Find(&list).Error
		return list, err
	})
}
