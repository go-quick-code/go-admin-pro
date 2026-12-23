package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/go-quick-code/go-admin-pro/internal/pkg/money"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/xerr"

	"github.com/go-quick-code/go-admin-pro/internal/module/mall/dto"
	"github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	mallrepo "github.com/go-quick-code/go-admin-pro/internal/module/mall/repository"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/web"
)

// product_spu.go 是商品 SPU/SKU 的管理端业务（issue #177，
// docs/mall-mvp-spec.md §3.2/§4；issue #191 稳定 SKU ID 增量保存，issue #195
// 规格重复/详情字节/并发删 SPU 防线，docs/mall-review-followup-spec.md
// §3/§5.4–§5.6）：
//   - 分页（分类/品牌/状态/关键词过滤）与详情（含 SKU 列表，主 SKU 恒首位）；
//   - 创建：category 必须存在（404）且为叶子分类（400）、brand 选填（非 0
//     必须存在，404）、name 租户内唯一（撞键 409）、图文详情 UTF-8 字节
//     ≤65535（400）、SKU 结构纯函数校验（单规格恰一空 properties SKU /
//     多规格至少一 SKU、同 SKU 属性 ID 不重复、同 SPU SKU 规格组合不重复
//     （忽略顺序））、规格引用的属性值必须存在且归属对应属性（400，repo
//     查询）——SKU 名称快照由服务端反查写入（客户端只收 ID，名称不采纳）；
//     携带非零 SKU ID → 400；SPU+SKU 同事务落库。
//   - 更新：字段全量覆盖 + SKU 集增量/全量保存（同事务）：至少一个 SKU 带
//     ID 时按稳定 SKU ID 增量保存（现存 ID 原地更新保留行 ID、不带 ID 新建、
//     未提交的现存 SKU 软删，携带失效/跨租户/重复 ID 400）；全部不带 ID 时
//     走旧式全量替换（软删全部旧 SKU 后新建）；事务内先锁定并复核主行存在
//     且未软删（并发删除/不存在 404 整事务回滚，不产生孤儿 SKU）；上下架
//     独立端点（PUT :id/status，0 下架 / 1 上架）。
//   - 删除：守卫「被订单引用禁删」（repo.CountOrdersBySPU，T6 trade_order
//     落地前恒 0——照 T3 countSPUsByCategory 预留谓词模式）+ 事务内先锁主行
//     再级联软删全部 SKU（SKU 无独立删除端点，不可孤儿；与更新同锁序避免
//     并发删除留下孤儿 SKU）。
//
// 字段级/结构级校验纯函数见 product_spu_rules.go（外部测试包测试）。

// ---------- 商品 SPU ----------

// spuFilter 校验并构造 SPU 列表筛选条件（列表分页与导出共用，status 枚举
// 非法 400）。
func spuFilter(req *dto.SPUPageReq) (mallrepo.SPUFilter, error) {
	if req.Status != nil {
		if err := ValidateSPUStatus(*req.Status); err != nil {
			return mallrepo.SPUFilter{}, err
		}
	}
	return mallrepo.SPUFilter{
		Name:       trimString(req.Name),
		CategoryID: req.CategoryID,
		BrandID:    req.BrandID,
		Status:     req.Status,
	}, nil
}

// PageProductSPUs 分页查询 SPU（分类/品牌/状态/关键词过滤，spec §4）。
func (s *Service) PageProductSPUs(ctx context.Context, req *dto.SPUPageReq) ([]model.ProductSPU, int64, error) {
	filter, err := spuFilter(req)
	if err != nil {
		return nil, 0, err
	}
	page := web.PageQuery{PageNo: req.PageNo, PageSize: req.PageSize}
	page.Normalize()
	return s.repo.ListSPUs(ctx, filter, page)
}

// GetProductSPU SPU 详情（含 SKU 列表：first DESC, id ASC——主 SKU 恒首位）。
// 不存在/跨租户统一 404，不泄露存在性。
func (s *Service) GetProductSPU(ctx context.Context, id int64) (*model.ProductSPU, error) {
	row, err := s.findSPU(ctx, id)
	if err != nil {
		return nil, err
	}
	skus, err := s.repo.ListSKUsBySPU(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	row.Skus = skus
	return row, nil
}

// CreateProductSPU 创建 SPU：校验归属（分类叶子 400 / 分类品牌存在 404）、
// 名称唯一（撞键 409）、SKU 不得携带非零 ID（400）、SKU 结构（纯函数）与
// 规格引用（属性值存在且归属，400）；校验、SKU 构建与 SPU+SKU 落库在同一
// 事务内完成，事务内自动回填 SPU ID。
func (s *Service) CreateProductSPU(ctx context.Context, req *dto.SPUSaveReq) (*model.ProductSPU, error) {
	var normalized *spuNormalized
	var row *model.ProductSPU
	err := s.repo.Transaction(ctx, func(tx *mallrepo.Repository) error {
		var err error
		// 校验与 SKU 构建（分类/品牌/属性值读取与规格快照反查）使用事务绑定
		// repo，与 SPU+SKU 落库同处一个事务（规格 §3）。
		normalized, err = normalizeSPUReq(ctx, tx, req)
		if err != nil {
			return err
		}
		if err := ValidateSPUSKUCreateIDs(skuRequestIDs(req.Skus)); err != nil {
			return err
		}
		skus, err := buildSKUs(ctx, tx, req.SpecType, req.Skus)
		if err != nil {
			return err
		}
		row = &model.ProductSPU{
			CategoryID:    normalized.categoryID,
			BrandID:       normalized.brandID,
			Name:          normalized.name,
			PicURL:        req.PicURL,
			SliderPicURLs: normalized.sliderPicURLs,
			Detail:        req.Detail,
			SpecType:      normalized.specType,
			MarketPrice:   normalized.marketPrice,
			Status:        normalized.status,
			Sort:          req.Sort,
		}
		if err := tx.CreateSPU(ctx, row); err != nil {
			return err
		}
		for i := range skus {
			skus[i].SPUID = row.ID
			skus[i].TenantID = row.TenantID
		}
		return tx.CreateSKUs(ctx, skus)
	})
	if err != nil {
		if mallrepo.IsDuplicateEntry(err) {
			name := ""
			if normalized != nil {
				name = normalized.name
			}
			return nil, xerr.Conflict("商品名称已存在：" + name)
		}
		return nil, err
	}
	return row, nil
}

// UpdateProductSPU 修改 SPU（id 在 body，与 CRM/ProTable 一致）：字段全量
// 覆盖 + SKU 集增量/全量替换（同事务）：
//   - 全部 SKU 都不带 ID：旧式全量替换（软删全部旧 SKU → 新 SKU 批量落库），
//     既有调用方与测试保持兼容；
//   - 至少一个 SKU 带 ID：携带的本 SPU 现存未删 SKU ID 原地更新并保留行 ID，
//     不带 ID 的提交项新建，未提交的现存 SKU 无条件软删（待支付订单取消/
//     超时关单仍按订单项 SKU ID 回补旧行，旧行不再可售）；不存在/属其它
//     SPU/跨租户/已软删统一 400「SKU 不属于该商品」，同请求重复 ID → 400。
//
// 名称唯一键兜底并发冲突；规格引用重新校验（旧引用不豁免）。校验、SKU
// 构建与 SKU 行变更在同一事务内完成（issue #191，docs/mall-review-followup-spec.md
// §3）；其中纯校验（重复 SKU ID）在开启事务/加锁前执行，避免先查库占锁才失败。
func (s *Service) UpdateProductSPU(ctx context.Context, req *dto.SPUUpdateReq) error {
	row, err := s.findSPU(ctx, req.ID)
	if err != nil {
		return err
	}
	ids := skuRequestIDs(req.Skus)
	incremental := hasNonZeroSKURequestID(ids)
	if incremental {
		if err := ValidateSPUSKUUpdateIDs(ids); err != nil {
			return err
		}
	}
	var normalized *spuNormalized
	var skus []model.ProductSKU
	err = s.repo.Transaction(ctx, func(tx *mallrepo.Repository) error {
		var err error
		// 校验与 SKU 构建（分类/品牌/属性值读取与规格快照反查）使用事务绑定
		// repo，与 SKU 行变更同处一个事务（规格 §3）；放在锁定主行之前，避免
		// 校验期间不必要地持有主行锁。
		normalized, err = normalizeSPUReq(ctx, tx, &req.SPUSaveReq)
		if err != nil {
			return err
		}
		skus, err = buildSKUs(ctx, tx, req.SpecType, req.Skus)
		if err != nil {
			return err
		}
		// 事务内锁定并复核 SPU 主行存在且未软删（issue #195，规格 §5.6）：
		// 与并发删除串行化；已被并发软删/不存在时返回 404 并回滚整个事务，
		// 不在已软删 SPU 下写 SKU 形成孤儿行。覆盖增量与旧式全量替换两条路径。
		locked, err := tx.LockSPUForUpdate(ctx, row.ID)
		if err != nil {
			return err
		}
		if !locked {
			return xerr.NotFound("商品不存在")
		}
		if incremental {
			if err := validateExistingSPUSKUs(ctx, tx, row.ID, skus); err != nil {
				return err
			}
		}
		fields := map[string]any{
			"category_id":     normalized.categoryID,
			"brand_id":        normalized.brandID,
			"name":            normalized.name,
			"pic_url":         req.PicURL,
			"slider_pic_urls": []byte(normalized.sliderPicURLs),
			"detail":          req.Detail,
			"spec_type":       normalized.specType,
			"market_price":    normalized.marketPrice,
			"sort":            req.Sort,
		}
		if req.Status != nil {
			fields["status"] = normalized.status
		}
		if err := tx.UpdateSPUFields(ctx, row.ID, fields); err != nil {
			return err
		}
		if !incremental {
			if err := tx.DeleteSKUsBySPU(ctx, row.ID); err != nil {
				return err
			}
			for i := range skus {
				skus[i].SPUID = row.ID
				skus[i].TenantID = row.TenantID
			}
			return tx.CreateSKUs(ctx, skus)
		}
		return updateSPUSKUsIncremental(ctx, tx, row.ID, row.TenantID, skus)
	})
	if err != nil {
		if mallrepo.IsDuplicateEntry(err) {
			name := ""
			if normalized != nil {
				name = normalized.name
			}
			return xerr.Conflict("商品名称已存在：" + name)
		}
		return err
	}
	return nil
}

// validateExistingSPUSKUs 校验增量更新提交项携带的 SKU ID 均属于当前 SPU、
// 未软删且属于当前租户：失效（不存在/其它 SPU/跨租户/已软删）统一 400
// 「SKU 不属于该商品」，不区分存在性（租户插件与 gorm 软删条件分别屏蔽跨
// 租户/已软删行）。
func validateExistingSPUSKUs(ctx context.Context, tx *mallrepo.Repository, spuID int64, skus []model.ProductSKU) error {
	ids := make([]int64, 0, len(skus))
	seen := make(map[int64]struct{}, len(skus))
	for _, sku := range skus {
		if sku.ID == 0 {
			continue
		}
		if _, ok := seen[sku.ID]; ok {
			continue
		}
		seen[sku.ID] = struct{}{}
		ids = append(ids, sku.ID)
	}
	rows, err := tx.ListSKUsByIDs(ctx, ids)
	if err != nil {
		return err
	}
	owned := make(map[int64]struct{}, len(rows))
	for _, r := range rows {
		if r.SPUID == spuID {
			owned[r.ID] = struct{}{}
		}
	}
	for _, sku := range skus {
		if sku.ID == 0 {
			continue
		}
		if _, ok := owned[sku.ID]; !ok {
			return xerr.BadRequest("SKU 不属于该商品")
		}
	}
	return nil
}

// updateSPUSKUsIncremental 执行稳定 SKU ID 增量写入：携带现存 ID 的行原地
// 更新（保留行 ID），不带 ID 的行新建，未提交的现存 SKU 无条件软删。
func updateSPUSKUsIncremental(
	ctx context.Context,
	tx *mallrepo.Repository,
	spuID, tenantID int64,
	skus []model.ProductSKU,
) error {
	submitted := make(map[int64]struct{}, len(skus))
	newSKUs := make([]model.ProductSKU, 0, len(skus))
	for i := range skus {
		sku := &skus[i]
		if sku.ID != 0 {
			submitted[sku.ID] = struct{}{}
			fields := map[string]any{
				"properties":   []byte(sku.Properties),
				"price":        sku.Price,
				"market_price": sku.MarketPrice,
				"pic_url":      sku.PicURL,
				"stock":        sku.Stock,
				"first":        sku.First,
			}
			if err := tx.UpdateSKUFields(ctx, spuID, sku.ID, fields); err != nil {
				return err
			}
			continue
		}
		sku.SPUID = spuID
		sku.TenantID = tenantID
		newSKUs = append(newSKUs, *sku)
	}
	existing, err := tx.ListSKUsBySPU(ctx, spuID)
	if err != nil {
		return err
	}
	omitted := make([]int64, 0)
	for _, old := range existing {
		if _, keep := submitted[old.ID]; !keep {
			omitted = append(omitted, old.ID)
		}
	}
	if err := tx.DeleteSKUsByIDs(ctx, spuID, omitted); err != nil {
		return err
	}
	return tx.CreateSKUs(ctx, newSKUs)
}

// UpdateProductSPUStatus 上下架（PUT :id/status）：0 下架 / 1 上架，双向
// 可逆（上下架是售卖边界不是状态机——无迁移约束，spec §3.4 状态机只锁订单）。
func (s *Service) UpdateProductSPUStatus(ctx context.Context, id int64, status int8) error {
	row, err := s.findSPU(ctx, id)
	if err != nil {
		return err
	}
	if err := ValidateSPUStatus(status); err != nil {
		return err
	}
	return s.repo.UpdateSPUFields(ctx, row.ID, map[string]any{"status": status})
}

// DeleteProductSPU 删除 SPU（软删）：守卫「被订单引用禁删」（409，spec §4）
// ——订单引用计数走 repo.CountOrdersBySPU（trade_order 随 T6 建表，本票恒
// 返 0，谓词调用点与纯函数先落位，T6 只换查询实现）；可删时同事务级联软删
// 全部 SKU（SKU 只经 SPU 创建/替换产生，SPU 删除后不可残留未删 SKU）。
func (s *Service) DeleteProductSPU(ctx context.Context, id int64) error {
	row, err := s.findSPU(ctx, id)
	if err != nil {
		return err
	}
	orderCount, err := s.repo.CountOrdersBySPU(ctx, row.ID)
	if err != nil {
		return err
	}
	if err := ValidateSPUDelete(SPUDeleteGuard{OrderCount: orderCount}); err != nil {
		return err
	}
	return s.repo.Transaction(ctx, func(tx *mallrepo.Repository) error {
		// 与更新同锁序（先锁 SPU 主行再级联软删 SKU）：避免并发更新已持有主行
		// 锁写入新 SKU 后，删除事务先删旧 SKU 再删主行留下孤儿 SKU（issue #195，
		// 规格 §5.6）。
		locked, err := tx.LockSPUForUpdate(ctx, row.ID)
		if err != nil {
			return err
		}
		if !locked {
			return xerr.NotFound("商品不存在")
		}
		if err := tx.DeleteSKUsBySPU(ctx, row.ID); err != nil {
			return err
		}
		return tx.DeleteSPU(ctx, row.ID)
	})
}

// findSPU 取 SPU 并做存在性校验（不存在/跨租户统一 404，不泄露存在性）。
func (s *Service) findSPU(ctx context.Context, id int64) (*model.ProductSPU, error) {
	row, err := s.repo.FindSPUByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, xerr.NotFound("商品不存在")
	}
	return row, nil
}

// spuNormalized 是 SPU 保存请求的归一化结果（校验后的可信字段集）。
type spuNormalized struct {
	categoryID    int64
	brandID       int64
	name          string
	sliderPicURLs json.RawMessage
	specType      int8
	marketPrice   money.Money
	status        int8
}

// normalizeSPUReq 校验并归一化 SPU 保存请求公共字段：名称（trim + 长度）、
// 上下架状态与规格类型枚举、市场价格非负（Money）、轮播图 JSON 化（空集
// 落 []）；分类必须存在且为叶子分类、品牌非 0 必须存在（引用校验带 IO，
// 使用调用方传入的事务绑定 repo，故在 service 层而非纯函数）。
func normalizeSPUReq(ctx context.Context, repo *mallrepo.Repository, req *dto.SPUSaveReq) (*spuNormalized, error) {
	name := trimString(req.Name)
	if err := ValidateSPUName(name); err != nil {
		return nil, err
	}
	if err := ValidateSPUDetail(req.Detail); err != nil {
		return nil, err
	}
	specType := req.SpecType
	if err := ValidateSPUSpecType(specType); err != nil {
		return nil, err
	}
	status := model.ProductSPUStatusOff
	if req.Status != nil {
		if err := ValidateSPUStatus(*req.Status); err != nil {
			return nil, err
		}
		status = *req.Status
	}
	marketPrice := money.FromCents(0)
	if req.MarketPrice != nil {
		marketPrice = *req.MarketPrice
		if err := ValidateNonNegativeMoney("市场价格", marketPrice); err != nil {
			return nil, err
		}
	}
	category, err := validateSPUCategory(ctx, repo, req.CategoryID)
	if err != nil {
		return nil, err
	}
	brandID := req.BrandID
	if brandID != 0 {
		if _, err := findBrandByRepo(ctx, repo, brandID); err != nil {
			return nil, err
		}
	}
	slider, err := marshalStringSlice(req.SliderPicURLs)
	if err != nil {
		return nil, xerr.Internal(err)
	}
	return &spuNormalized{
		categoryID:    category.ID,
		brandID:       brandID,
		name:          name,
		sliderPicURLs: slider,
		specType:      specType,
		marketPrice:   marketPrice,
		status:        status,
	}, nil
}

// validateSPUCategory 校验 SPU 归属分类：必须存在（404，跨租户不可见）且为
// 叶子分类（400，spec §3.2「叶子才可挂 SPU」——两级树下有子级的根分类不可
// 挂商品；子分类恒为叶子）。repo 为事务绑定仓。
func validateSPUCategory(ctx context.Context, repo *mallrepo.Repository, categoryID int64) (*model.ProductCategory, error) {
	row, err := findCategoryByRepo(ctx, repo, categoryID)
	if err != nil {
		return nil, err
	}
	children, err := repo.CountCategoryChildren(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	if children > 0 {
		return nil, xerr.BadRequest(fmt.Sprintf("分类 %q 存在子分类：商品只能挂叶子分类（spec §3.2）", row.Name))
	}
	return row, nil
}

// skuPropertySnapshot 是 SKU properties JSON 快照的元素形状（spec §3.2：
// [{propertyId,propertyName,valueId,valueName}]）。ID 引用主数据，名称由
// 服务端落库时反查写入（快照口径：主数据改名/软删不影响已建 SKU 与 T6
// 订单成交快照的展示）。
type skuPropertySnapshot struct {
	PropertyID   int64  `json:"propertyId"`
	PropertyName string `json:"propertyName"`
	ValueID      int64  `json:"valueId"`
	ValueName    string `json:"valueName"`
}

// buildSKUs 校验并构建 SKU 实体集（repo 为调用方事务绑定仓，规格引用读取
// 与规格快照反查在同一事务内完成）：
//  1. 拍平 dto → 纯函数结构校验（单/多规格 SKU 数量、规格项、主 SKU 至多一个）；
//  2. 逐规格项校验引用：属性值必须存在（400，跨租户/软删不可见）、必须归属
//     所声明的属性（400）、属性名存在（400）——名称快照反查带缓存；
//  3. SKU 售价必须 > 0、划线价非负、库存非负（纯函数）；主 SKU 缺省取
//     首条（前端不选也能落库）。SPU ID 由调用方在 SPU 主行落库后回填。
func buildSKUs(ctx context.Context, repo *mallrepo.Repository, specType int8, reqs []dto.SPUSkuReq) ([]model.ProductSKU, error) {
	inputs := make([]SkuRuleInput, 0, len(reqs))
	for _, req := range reqs {
		refs := make([]PropertyValueRef, 0, len(req.Properties))
		for _, p := range req.Properties {
			refs = append(refs, PropertyValueRef{PropertyID: p.PropertyID, ValueID: p.ValueID})
		}
		inputs = append(inputs, SkuRuleInput{
			Properties:  refs,
			Price:       req.Price,
			MarketPrice: skuMarketPrice(req.MarketPrice),
			Stock:       req.Stock,
			First:       req.First,
		})
	}
	if err := ValidateSPUSKUs(specType, inputs); err != nil {
		return nil, err
	}
	// 名称快照反查缓存：同一属性值在同一 SPU 的多条 SKU 中重复出现只查一次。
	propNameCache := make(map[int64]string)
	valueCache := make(map[int64]model.ProductPropertyValue)
	skus := make([]model.ProductSKU, 0, len(reqs))
	// 主 SKU 兜底：多规格全未显式指定 first 时取首条（展示口径稳定）；
	// 单规格唯一 SKU 恒为主 SKU。
	hasExplicitFirst := false
	for _, req := range reqs {
		if req.First {
			hasExplicitFirst = true
			break
		}
	}
	for i, req := range reqs {
		snapshots := make([]skuPropertySnapshot, 0, len(req.Properties))
		for _, p := range req.Properties {
			value, err := lookupPropertyValue(ctx, repo, p.PropertyID, p.ValueID, propNameCache, valueCache)
			if err != nil {
				return nil, err
			}
			snapshots = append(snapshots, skuPropertySnapshot{
				PropertyID:   p.PropertyID,
				PropertyName: propNameCache[p.PropertyID],
				ValueID:      p.ValueID,
				ValueName:    value.Name,
			})
		}
		properties, err := json.Marshal(snapshots)
		if err != nil {
			return nil, fmt.Errorf("序列化 SKU 规格快照: %w", err)
		}
		marketPrice := skuMarketPrice(req.MarketPrice)
		if err := ValidatePositiveMoney("SKU 售价", req.Price); err != nil {
			return nil, err
		}
		if err := ValidateNonNegativeMoney("SKU 划线价", marketPrice); err != nil {
			return nil, err
		}
		if err := ValidateSKUStock(req.Stock); err != nil {
			return nil, fmt.Errorf("第 %d 条 SKU：%w", i+1, err)
		}
		first := int8(0)
		switch {
		case req.First:
			first = 1
		case specType == model.ProductSpecTypeSingle:
			// 单规格唯一 SKU 恒为主 SKU。
			first = 1
		case !hasExplicitFirst && i == 0:
			// 多规格全未指定主 SKU：首条兜底。
			first = 1
		}
		skuRow := model.ProductSKU{
			Properties:  json.RawMessage(properties),
			Price:       req.Price,
			MarketPrice: marketPrice,
			PicURL:      req.PicURL,
			Stock:       req.Stock,
			First:       first,
		}
		// 更新路径携带的现存 SKU ID（创建/旧式全量替换恒 0）。
		skuRow.ID = req.ID
		skus = append(skus, skuRow)
	}
	return skus, nil
}

// skuRequestIDs 收集 SKU 保存项携带的 ID（0 表示新建/未携带）。
func skuRequestIDs(reqs []dto.SPUSkuReq) []int64 {
	ids := make([]int64, len(reqs))
	for i, req := range reqs {
		ids[i] = req.ID
	}
	return ids
}

// hasNonZeroSKURequestID 报告 SKU 保存项是否存在非零 SKU ID：全零请求走
// 旧式全量替换语义，否则走稳定 SKU ID 增量保存。
func hasNonZeroSKURequestID(ids []int64) bool {
	for _, id := range ids {
		if id != 0 {
			return true
		}
	}
	return false
}

// skuMarketPrice 取 SKU 划线价，未填（nil）默认 0.00。
func skuMarketPrice(m *money.Money) money.Money {
	if m == nil {
		return money.FromCents(0)
	}
	return *m
}

// lookupPropertyValue 校验并缓存规格引用的属性值与属性名：属性值必须存在
// （400：SKU 规格引用是请求体结构的一部分，引用失效即非法输入——照 T3
// 分类父级不存在的 400 口径；租户插件隔离下跨租户/软删 ID 同样落到此处，
// 不泄露存在性）、必须归属所声明的属性（400）、归属属性名必须存在（400）。
// repo 为调用方事务绑定仓。
func lookupPropertyValue(
	ctx context.Context,
	repo *mallrepo.Repository,
	propertyID, valueID int64,
	propNameCache map[int64]string,
	valueCache map[int64]model.ProductPropertyValue,
) (model.ProductPropertyValue, error) {
	if value, ok := valueCache[valueID]; ok {
		if value.PropertyID != propertyID {
			return model.ProductPropertyValue{}, xerr.BadRequest(
				fmt.Sprintf("SKU 规格引用不归属：属性值 %d 属于属性 %d，声明为 %d", valueID, value.PropertyID, propertyID))
		}
		return value, nil
	}
	row, err := repo.FindPropertyValueByID(ctx, valueID)
	if err != nil {
		return model.ProductPropertyValue{}, err
	}
	if row == nil {
		return model.ProductPropertyValue{}, xerr.BadRequest(
			fmt.Sprintf("SKU 规格引用的属性值不存在（valueId=%d）", valueID))
	}
	if row.PropertyID != propertyID {
		return model.ProductPropertyValue{}, xerr.BadRequest(
			fmt.Sprintf("SKU 规格引用不归属：属性值 %q 属于属性 %d，声明为 %d", row.Name, row.PropertyID, propertyID))
	}
	if _, ok := propNameCache[row.PropertyID]; !ok {
		property, err := findPropertyByRepo(ctx, repo, row.PropertyID)
		if err != nil {
			return model.ProductPropertyValue{}, err
		}
		propNameCache[row.PropertyID] = property.Name
	}
	valueCache[valueID] = *row
	return *row, nil
}

// marshalStringSlice 把字符串数组序列化为 JSON（空集落 []，满足 JSON 列
// NOT NULL 约束）。
func marshalStringSlice(items []string) (json.RawMessage, error) {
	if len(items) == 0 {
		return json.RawMessage("[]"), nil
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}
