package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/go-quick-code/go-admin-pro/internal/module/mall/dto"
	"github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	mallrepo "github.com/go-quick-code/go-admin-pro/internal/module/mall/repository"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/money"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/xerr"
)

// trade_cart.go 是购物车 C 端业务（issue #179，docs/mall-mvp-spec.md §3.3/§4）：
// 加购（同 SKU 合并数量）/数量修改/选中切换/删除/我的购物车（SKU 现价与
// 库存展示）。归属防线：全部读写恒带 user_id 谓词（越权一律 404，不泄露
// 存在性）；加购边界：SKU 必须属于上架 SPU（下架 409）。

// AppAddCart 加购（POST /mall/app/cart）：skuId + count 正整数；同 SKU 合并
// 数量（事务内 upsert 原子递增后读回合并结果，超过 MaxOrderItemCount 回滚
// 并 409；不先 SELECT ... FOR UPDATE 锁槽位——并发不同用户首次加购同一 SKU
// 会在唯一键间隙锁上互相死锁）；SKU 必须存在且归属上架 SPU（下架 409「商品
// 已下架」，不存在 404——不泄露存在性）。缺租户上下文 fail-closed 401（不落
// tenant_id=0 脏数据）。
func (s *Service) AppAddCart(ctx context.Context, userID int64, req *dto.AppCartAddReq) error {
	tenantID := mallTenantID(ctx)
	if tenantID == 0 {
		return xerr.Unauthorized("")
	}
	if err := ValidateOrderItemCount(req.Count); err != nil {
		return err
	}
	sku, _, err := s.findSaleableSKU(ctx, req.SKUID)
	if err != nil {
		return err
	}
	return s.repo.Transaction(ctx, func(tx *mallrepo.Repository) error {
		if err := tx.UpsertCartMerge(ctx, &model.TradeCart{
			TenantID: tenantID,
			UserID:   userID,
			SPUID:    sku.SPUID,
			SKUID:    sku.ID,
			Count:    req.Count,
			Selected: 1,
		}); err != nil {
			return err
		}
		// 合并上限检查：upsert 行锁串行化同 (user, sku) 并发合并；读回结果
		// 越界则返回 409，由外层 Transaction 回滚本次合并（不落部分增量）。
		merged, err := tx.FindCartByUserSKU(ctx, userID, sku.ID)
		if err != nil {
			return err
		}
		if merged != nil && merged.Count > MaxOrderItemCount {
			return xerr.Conflict(fmt.Sprintf("购物车数量合并后为 %d，超过上限：期望不超过 %d",
				merged.Count, MaxOrderItemCount))
		}
		return nil
	})
}

// findSaleableSKU 加购/结算共用的售卖边界校验：SKU 存在（404）且其 SPU 存在
// 且上架（409「商品已下架」）。返回 SKU 与 SPU（下单快照取现值）。
func (s *Service) findSaleableSKU(ctx context.Context, skuID int64) (*model.ProductSKU, *model.ProductSPU, error) {
	sku, err := s.findSKU(ctx, skuID)
	if err != nil {
		return nil, nil, err
	}
	spu, err := s.repo.FindSPUByID(ctx, sku.SPUID)
	if err != nil {
		return nil, nil, err
	}
	if spu == nil || spu.Status != model.ProductSPUStatusOn {
		return nil, nil, xerr.Conflict("商品已下架")
	}
	return sku, spu, nil
}

// findSKU 按 ID 查 SKU（404 不泄露存在性）。
func (s *Service) findSKU(ctx context.Context, skuID int64) (*model.ProductSKU, error) {
	rows, err := s.repo.ListSKUsByIDs(ctx, []int64{skuID})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, xerr.NotFound("商品不存在")
	}
	return &rows[0], nil
}

// AppUpdateCartCount 修改加购数量（PUT /mall/app/cart/:id/count）：绝对值
// 覆盖，正整数校验；行不存在/跨会员 404。
func (s *Service) AppUpdateCartCount(ctx context.Context, userID, cartID int64, count int) error {
	if err := ValidateOrderItemCount(count); err != nil {
		return err
	}
	rows, err := s.repo.UpdateCartCount(ctx, cartID, userID, count)
	if err != nil {
		return err
	}
	if rows == 0 {
		return xerr.NotFound("购物车项不存在")
	}
	return nil
}

// AppSelectCart 结算选中切换（PUT /mall/app/cart/:id/selected）：selected ∈
// {0,1}（400）；行不存在/跨会员 404。
func (s *Service) AppSelectCart(ctx context.Context, userID, cartID int64, selected int8) error {
	if selected != 0 && selected != 1 {
		return xerr.BadRequest(fmt.Sprintf("selected 取值 %d 不合法：期望 0（未选中）或 1（选中）", selected))
	}
	rows, err := s.repo.UpdateCartSelected(ctx, cartID, userID, selected)
	if err != nil {
		return err
	}
	if rows == 0 {
		return xerr.NotFound("购物车项不存在")
	}
	return nil
}

// AppDeleteCart 删除购物车行（POST /mall/app/cart/delete，批量）：IDs 去重
// 后事务内删除，影响行数必须等于去重后的数量；不等（含他人/不存在 ID）整体
// 回滚 + 404——全或无，不部分删除（防越权/脏 ID 静默吞掉部分行）。
func (s *Service) AppDeleteCart(ctx context.Context, userID int64, ids []int64) error {
	if len(ids) == 0 {
		return xerr.BadRequest("请选择要删除的购物车项")
	}
	unique := make([]int64, 0, len(ids))
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return s.repo.Transaction(ctx, func(tx *mallrepo.Repository) error {
		rows, err := tx.DeleteCartRows(ctx, userID, unique)
		if err != nil {
			return err
		}
		if rows != int64(len(unique)) {
			return xerr.NotFound("购物车项不存在")
		}
		return nil
	})
}

// AppListCart 我的购物车（GET /mall/app/cart）：全量行 + SKU 现价/现库存/
// 规格图与 SPU 名称/主图/上架态（spec §4「我的购物车（含 SKU 现价与库存
// 展示）」）；汇总为选中项口径（与结算试算同源）。SKU/SPU 已被软删的行
// 照旧展示快照（count/selected），SKU 现值置空、OnSale=false。
func (s *Service) AppListCart(ctx context.Context, userID int64) (*dto.AppCartListResp, error) {
	rows, err := s.repo.ListCartsByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	items := make([]dto.AppCartItem, 0, len(rows))
	var selectedLines []OrderItemLine
	var selectedCount int
	for i := range rows {
		row := &rows[i]
		item := dto.AppCartItem{
			ID:       row.ID,
			SPUID:    row.SPUID,
			SKUID:    row.SKUID,
			Count:    row.Count,
			Selected: row.Selected,
		}
		sku, spu, err := s.loadCartSkuSpu(ctx, row)
		if err != nil {
			return nil, err
		}
		if sku != nil {
			item.Properties = sku.Properties
			item.SKUPicURL = sku.PicURL
			item.Price = sku.Price
			item.Stock = sku.Stock
			subtotal, err := OrderItemSubtotal(sku.Price, row.Count)
			if err != nil {
				return nil, orderAmountError(err)
			}
			item.Subtotal = subtotal
		}
		if spu != nil {
			item.SPUName = spu.Name
			item.SPUPicURL = spu.PicURL
			item.OnSale = spu.Status == model.ProductSPUStatusOn
			if sku == nil {
				// SKU 软删：图片回落 SPU 主图（展示口径）。
				item.SKUPicURL = spu.PicURL
			}
		}
		if row.Selected == 1 && sku != nil && item.OnSale {
			selectedCount++
			selectedLines = append(selectedLines, OrderItemLine{Price: sku.Price, Count: row.Count})
		}
		items = append(items, item)
	}
	amounts, err := ComputeOrderAmount(selectedLines, money.FromCents(0), money.FromCents(0))
	if err != nil {
		return nil, orderAmountError(err)
	}
	return &dto.AppCartListResp{
		Items: items,
		Summary: dto.AppCartSummary{
			SelectedCount: selectedCount,
			TotalQuantity: amounts.TotalQuantity,
			ItemMoney:     amounts.ItemMoney,
		},
	}, nil
}

// loadCartSkuSpu 购物车行的 SKU/SPU 现值（批量端点外单行查询——购物车行数
// 量级小）；查不到（软删）返回 nil（不阻断列表），repo 读取失败返回并向上
// 传播（不静默降级为「商品缺失」）。
func (s *Service) loadCartSkuSpu(ctx context.Context, row *model.TradeCart) (*model.ProductSKU, *model.ProductSPU, error) {
	skus, err := s.repo.ListSKUsByIDs(ctx, []int64{row.SKUID})
	if err != nil {
		return nil, nil, err
	}
	if len(skus) == 0 {
		return nil, nil, nil
	}
	spus, err := s.repo.ListSPUsByIDs(ctx, []int64{row.SPUID})
	if err != nil {
		return nil, nil, err
	}
	if len(spus) == 0 {
		return &skus[0], nil, nil
	}
	return &skus[0], &spus[0], nil
}

// settlementLine 是试算/下单共用的结算行（购物车选中项 × SKU/SPU 现值）。
type settlementLine struct {
	CartID   int64
	SKUID    int64
	SPUID    int64
	SPUName  string
	SKUPic   string
	Props    json.RawMessage
	Price    money.Money
	Count    int
	Subtotal money.Money
}

// loadSettlementLines 读选中购物车项并对账商品现值（试算入口：走模块主句柄）。
func (s *Service) loadSettlementLines(ctx context.Context, userID int64) ([]settlementLine, error) {
	return s.loadSettlementLinesIn(ctx, s.repo, userID)
}

// loadSettlementLinesIn 读选中购物车项并对账商品现值（试算与下单共用；repo
// 句柄由调用方传入——下单事务内核传绑定事务的 tx，保证「读选中项 → 扣库存 →
// 落单」在同一事务快照上）：选中项为空 400；SKU 缺失/与购物车行 SPU 归属不符
// 409（商品信息已变更）；SPU 下架/缺失 409。返回结算行（现价快照输入）。
func (s *Service) loadSettlementLinesIn(ctx context.Context, r *mallrepo.Repository, userID int64) ([]settlementLine, error) {
	carts, err := r.ListSelectedCarts(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(carts) == 0 {
		return nil, xerr.BadRequest("请先选择要结算的商品")
	}
	skuIDs := make([]int64, 0, len(carts))
	spuIDs := make([]int64, 0, len(carts))
	for _, c := range carts {
		skuIDs = append(skuIDs, c.SKUID)
		spuIDs = append(spuIDs, c.SPUID)
	}
	skus, err := r.ListSKUsByIDs(ctx, skuIDs)
	if err != nil {
		return nil, err
	}
	skuByID := make(map[int64]*model.ProductSKU, len(skus))
	for i := range skus {
		skuByID[skus[i].ID] = &skus[i]
	}
	spus, err := r.ListSPUsByIDs(ctx, spuIDs)
	if err != nil {
		return nil, err
	}
	spuByID := make(map[int64]*model.ProductSPU, len(spus))
	for i := range spus {
		spuByID[spus[i].ID] = &spus[i]
	}
	lines := make([]settlementLine, 0, len(carts))
	for _, c := range carts {
		sku, ok := skuByID[c.SKUID]
		if !ok || sku.SPUID != c.SPUID {
			// SKU 已软删/跨 SPU：商品信息已变更，让用户重新加购（409）。
			return nil, xerr.Conflict("商品信息已变更，请重新加购")
		}
		spu := spuByID[c.SPUID]
		if spu == nil || spu.Status != model.ProductSPUStatusOn {
			return nil, xerr.Conflict("商品已下架：" + spuNameOr(spu, c.SPUID))
		}
		if err := ValidateOrderItemCount(c.Count); err != nil {
			return nil, xerr.Conflict("购物车数量异常，请修改数量后重试")
		}
		pic := sku.PicURL
		if pic == "" {
			pic = spu.PicURL
		}
		subtotal, err := OrderItemSubtotal(sku.Price, c.Count)
		if err != nil {
			return nil, orderAmountError(err)
		}
		lines = append(lines, settlementLine{
			CartID:   c.ID,
			SKUID:    sku.ID,
			SPUID:    spu.ID,
			SPUName:  spu.Name,
			SKUPic:   pic,
			Props:    sku.Properties,
			Price:    sku.Price,
			Count:    c.Count,
			Subtotal: subtotal,
		})
	}
	return lines, nil
}

// spuNameOr 兜底文案（SPU 行缺失时退化为 ID，避免空文案）。
func spuNameOr(spu *model.ProductSPU, id int64) string {
	if spu != nil {
		return spu.Name
	}
	return fmt.Sprintf("#%d", id)
}
