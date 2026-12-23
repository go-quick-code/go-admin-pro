package service

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/go-quick-code/go-admin-pro/internal/module/mall/dto"
	"github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	mallrepo "github.com/go-quick-code/go-admin-pro/internal/module/mall/repository"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/money"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/web"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/xerr"
)

// trade_app.go 是交易域 C 端订单业务（issue #179，docs/mall-mvp-spec.md
// §3.3/§3.4/§4）：结算试算（选中项 + 默认地址 + 金额，不下单）、创建订单
//（收货地址 id + 备注，按选中项结算，下单即扣库存）、我的订单分页（状态
// 过滤）/详情（含 items）/取消（回补库存）、我的积分流水分页（复用 T2
// 的 repo.ListPointRecords）。
//
// 越权防线（spec §4）：订单/购物车/地址查询全部带 user_id 谓词——会员 A
// 拿不到会员 B 的行，一律 404（不泄露存在性）。
// 金额不变量（spec §3.4）：金额三列全部服务端定（ComputeOrderAmount），
// 客户端金额不采纳；item_money = Σ subtotal、pay_money = item − discount +
// postage（discount/postage 恒 0 落列，spec §7 裁决 8）。
// 库存不变量（spec §3.4）：下单即扣减（行锁条件 UPDATE，0 行 → 409），
// 取消回补（同形状 + ?）；扣减/回补与订单状态迁移同事务。

// AppSettlementPreview 结算试算（GET /mall/app/trade/settlement，不下单）：
// 选中购物车项 + 默认地址 + 金额三列。无默认地址时 address=null（前端引导
// 选地址）；无选中项 400。
func (s *Service) AppSettlementPreview(ctx context.Context, userID int64) (*dto.AppSettlementResp, error) {
	lines, err := s.loadSettlementLines(ctx, userID)
	if err != nil {
		return nil, err
	}
	return s.settlementResp(ctx, userID, lines)
}

// settlementResp 组装试算响应（试算与下单前核对共用）：金额三列服务端定
// （discount/postage 恒 0，spec §7 裁决 8）+ 默认地址（is_default=1，缺省 null）。
func (s *Service) settlementResp(ctx context.Context, userID int64, lines []settlementLine) (*dto.AppSettlementResp, error) {
	amountLines := make([]OrderItemLine, 0, len(lines))
	items := make([]dto.AppSettlementItem, 0, len(lines))
	for _, l := range lines {
		amountLines = append(amountLines, OrderItemLine{Price: l.Price, Count: l.Count})
		items = append(items, dto.AppSettlementItem{
			SPUID:      l.SPUID,
			SKUID:      l.SKUID,
			SPUName:    l.SPUName,
			SKUPicURL:  l.SKUPic,
			Properties: l.Props,
			Price:      l.Price,
			Count:      l.Count,
			Subtotal:   l.Subtotal,
		})
	}
	amounts, err := ComputeOrderAmount(amountLines, money.FromCents(0), money.FromCents(0))
	if err != nil {
		return nil, orderAmountError(err)
	}
	address, err := s.defaultAddress(ctx, userID)
	if err != nil {
		return nil, err
	}
	return &dto.AppSettlementResp{
		Items:         items,
		Address:       address,
		TotalQuantity: amounts.TotalQuantity,
		ItemMoney:     amounts.ItemMoney,
		DiscountMoney: amounts.DiscountMoney,
		Postage:       amounts.Postage,
		PayMoney:      amounts.PayMoney,
	}, nil
}

// defaultAddress 读默认收货地址（is_default=1；无地址返回 nil——试算不因
// 缺地址失败，创建订单才强制）。repo 读取失败向上传播，不静默降级为无地址。
func (s *Service) defaultAddress(ctx context.Context, userID int64) (*dto.AppAddress, error) {
	addresses, err := s.repo.ListAllAddressesByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(addresses) == 0 {
		return nil, nil
	}
	for i := range addresses {
		if addresses[i].IsDefault == 1 {
			return appAddressFrom(&addresses[i]), nil
		}
	}
	// 无显式默认：取清单首位（ListAllAddressesByUser 默认在前、id ASC）。
	return appAddressFrom(&addresses[0]), nil
}

// appAddressFrom 规整 C 端地址视图。
func appAddressFrom(row *model.MemberAddress) *dto.AppAddress {
	return &dto.AppAddress{
		ID:             row.ID,
		ReceiverName:   row.ReceiverName,
		ReceiverMobile: row.ReceiverMobile,
		Province:       row.Province,
		City:           row.City,
		District:       row.District,
		Detail:         row.Detail,
		IsDefault:      row.IsDefault,
	}
}

// AppCreateOrder 创建订单（POST /mall/app/trade/order）：收货地址 id（必须
// 属于当前会员，否则 404）+ 备注，按选中购物车项结算。单事务内完成：
//
//  1. 校验收货地址归属（404）；
//  2. 读选中购物车项 + 商品现值对账（空 400 / 信息变更或下架 409）；
//  3. mall_sequence 事务内发放 SO 单号（先取序列行锁、再写业务行——
//     internal/pkg/sequence 锁序约定）；
//  4. 金额三列试算（服务端定；金额越界 400，在扣库存前拒绝）；
//  5. 逐 SKU 行锁扣减库存（条件 UPDATE，0 行 → 409 库存不足）；
//  6. 订单 + 订单项落库（成交快照：spu_name/sku_pic/properties/price 现值；
//     金额三列服务端定；收货快照取自地址）；
//  7. 按实际结算的购物车行 ID 清掉已结算项（同事务；只删本次结算的 ID，
//     不按 selected=1 全删——order 事务快照外并发新加购的选中行保留）。
//
// 事务提交后「下单即建支付单」（issue #181，T8，主会话裁决为不同事务）：
// paySvc.CreateOrder 独立事务挂单（merchant_order_id = SO 号幂等）并把
// payOrderId 记回（UpdateOrderPayOrder 首绑补写）。建单失败不回滚 mall
// 订单——订单留待支付、payOrderId 保持 0，C 端重试发起支付时补建
// （AppPayOrder 同号幂等建单）；详见 linkPayOrderAfterCreate。
//
// 幂等口径（spec §3.4）：重复提交同购物车结算产生新订单（不做幂等键）。
func (s *Service) AppCreateOrder(ctx context.Context, userID int64, req *dto.AppCreateOrderReq, userIP string) (*dto.AppCreateOrderResp, error) {
	tenantID := mallTenantID(ctx)
	if tenantID == 0 {
		// 库存扣减/序列发放走显式租户参数：缺租户上下文宁可拒绝。
		return nil, xerr.Unauthorized("")
	}
	var out *dto.AppCreateOrderResp
	err := s.repo.Transaction(ctx, func(tx *mallrepo.Repository) error {
		var err error
		out, err = s.createOrderTx(ctx, tx, tenantID, userID, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	// 下单即建支付单（不同事务）：mall 订单已提交，pay 挂单是独立事务的
	// 后置步骤（失败仅告警不回滚，口径见函数头与 linkPayOrderAfterCreate）。
	s.linkPayOrderAfterCreate(ctx, tenantID, userID, out, userIP)
	return out, nil
}

// createOrderTx 是创建订单的事务内核（步骤见 AppCreateOrder 注释）。
func (s *Service) createOrderTx(ctx context.Context, tx *mallrepo.Repository, tenantID, userID int64, req *dto.AppCreateOrderReq) (*dto.AppCreateOrderResp, error) {
	// 1) 收货地址归属校验（404：不存在/跨租户/跨会员不可区分）。
	address, err := tx.FindAddressByID(ctx, req.AddressID)
	if err != nil {
		return nil, err
	}
	if address == nil || address.UserID != userID {
		return nil, xerr.NotFound("收货地址不存在")
	}
	// 2) 选中项 + 商品现值对账（空 400 / 变更 409；tx 句柄保证同事务快照）。
	lines, err := s.loadSettlementLinesIn(ctx, tx, userID)
	if err != nil {
		return nil, err
	}
	// 3) SO 单号（事务内发放：先取序列行锁、再写业务行）。
	no, err := s.nextOrderNoInTx(ctx, tx, tenantID)
	if err != nil {
		return nil, err
	}
	// 4) 金额三列（服务端定）：越界在扣减库存前拒绝 400。
	amountLines := make([]OrderItemLine, 0, len(lines))
	for _, l := range lines {
		amountLines = append(amountLines, OrderItemLine{Price: l.Price, Count: l.Count})
	}
	amounts, err := ComputeOrderAmount(amountLines, money.FromCents(0), money.FromCents(0))
	if err != nil {
		return nil, orderAmountError(err)
	}
	// 5) 逐 SKU 行锁扣减库存（0 行 → 409；SKU 现值已在对账时读得）。按
	// SKUID 升序加锁（不按购物车行序）：与取消/关单的回补路径（同按 SKUID
	// 升序）保持全局一致的加锁顺序，避免两笔多 SKU 订单互持对方所需行锁
	// 造成 InnoDB 死锁（1213 → 500）。订单项仍按购物车行序落库。
	deductLines := append([]settlementLine(nil), lines...)
	sort.Slice(deductLines, func(i, j int) bool { return deductLines[i].SKUID < deductLines[j].SKUID })
	for _, l := range deductLines {
		rows, err := tx.DeductSKUStock(ctx, tenantID, l.SKUID, l.Count)
		if err != nil {
			return nil, err
		}
		if rows == 0 {
			return nil, xerr.Conflict("库存不足：" + l.SPUName)
		}
	}
	// 6) 订单/订单项落库（成交快照）。
	order := &model.TradeOrder{
		TenantID:       tenantID,
		No:             no,
		UserID:         userID,
		Status:         model.TradeOrderStatusPending,
		Type:           0,
		UserRemark:     trimString(req.UserRemark),
		TotalQuantity:  amounts.TotalQuantity,
		ItemMoney:      amounts.ItemMoney,
		DiscountMoney:  amounts.DiscountMoney,
		Postage:        amounts.Postage,
		PayMoney:       amounts.PayMoney,
		ReceiverName:   address.ReceiverName,
		ReceiverMobile: address.ReceiverMobile,
		ReceiverArea:   receiverArea(address),
		ReceiverDetail: address.Detail,
	}
	if err := tx.CreateOrder(ctx, order); err != nil {
		return nil, err
	}
	items := make([]model.TradeOrderItem, 0, len(lines))
	for _, l := range lines {
		items = append(items, model.TradeOrderItem{
			TenantID:      tenantID,
			OrderID:       order.ID,
			UserID:        userID,
			SPUID:         l.SPUID,
			SKUID:         l.SKUID,
			SPUName:       l.SPUName,
			SKUPic:        l.SKUPic,
			SKUProperties: ensureRawJSON(l.Props),
			Price:         l.Price,
			Count:         l.Count,
			Subtotal:      l.Subtotal,
		})
	}
	if err := tx.CreateOrderItems(ctx, items); err != nil {
		return nil, err
	}
	// 7) 清掉已结算的购物车行（按本次结算行的 CartID，与订单落库同事务；
	// 只删结算过的行，事务快照外并发新加购/新选中的行保留）。
	cartIDs := make([]int64, 0, len(lines))
	for _, l := range lines {
		cartIDs = append(cartIDs, l.CartID)
	}
	if _, err := tx.DeleteCartRows(ctx, userID, cartIDs); err != nil {
		return nil, err
	}
	return &dto.AppCreateOrderResp{ID: order.ID, No: order.No, PayMoney: order.PayMoney}, nil
}

// receiverArea 收货地区拼接（province/city/district 空格拼接，缺项跳过——
// spec §3.3「receiver_area（province city district 拼接）」）。
func receiverArea(a *model.MemberAddress) string {
	parts := make([]string, 0, 3)
	for _, v := range []string{a.Province, a.City, a.District} {
		if v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, " ")
}

// ensureRawJSON 保证 JSON 列非 nil（空值落 []，满足 NOT NULL，照 SPU 落库口径）。
func ensureRawJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("[]")
	}
	return raw
}

// AppPageOrders 我的订单分页（GET /mall/app/trade/order/page）：user_id 恒取
// 当前会员（越权谓词）；status 过滤 ∈ 五态枚举（非法 400）。分页项含订单
// 主行（items 随详情端点，列表不带）。
func (s *Service) AppPageOrders(ctx context.Context, userID int64, req *dto.AppOrderPageReq) ([]dto.AppOrderResp, int64, error) {
	var status *int8
	if req.Status != nil {
		if !model.IsTradeOrderStatus(*req.Status) {
			return nil, 0, orderStatusFilterError(*req.Status)
		}
		status = req.Status
	}
	page := web.PageQuery{PageNo: req.PageNo, PageSize: req.PageSize}
	page.Normalize()
	orders, total, err := s.repo.ListOrders(ctx, mallrepo.OrderFilter{UserID: userID, Status: status}, page)
	if err != nil {
		return nil, 0, err
	}
	// 收窄为 C 端订单视图（与详情同源 appOrderResp）：剥离 model.TradeOrder
	// 上的 adminRemark/payOrderId/payOrderNo/payChannelCode/type/tenantId 等
	// 管理面字段；列表不带 items（空切片）。
	out := make([]dto.AppOrderResp, 0, len(orders))
	for i := range orders {
		out = append(out, *appOrderResp(&orders[i], nil))
	}
	return out, total, nil
}

// AppGetOrder 我的订单详情（GET /mall/app/trade/order/:id）：user_id 越权
// 谓词——不存在/跨租户/跨会员统一 404（不泄露存在性）；含 items。
func (s *Service) AppGetOrder(ctx context.Context, userID, orderID int64) (*dto.AppOrderResp, error) {
	order, err := s.repo.FindOrderByID(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if order == nil || order.UserID != userID {
		return nil, xerr.NotFound("订单不存在")
	}
	items, err := s.repo.ListOrderItemsByOrder(ctx, order.ID)
	if err != nil {
		return nil, err
	}
	return appOrderResp(order, items), nil
}

// appOrderResp 规整 C 端订单视图（主行 + items）。
func appOrderResp(order *model.TradeOrder, items []model.TradeOrderItem) *dto.AppOrderResp {
	out := &dto.AppOrderResp{
		ID:             order.ID,
		No:             order.No,
		Status:         order.Status,
		UserRemark:     order.UserRemark,
		TotalQuantity:  order.TotalQuantity,
		ItemMoney:      order.ItemMoney,
		DiscountMoney:  order.DiscountMoney,
		Postage:        order.Postage,
		PayMoney:       order.PayMoney,
		ReceiverName:   order.ReceiverName,
		ReceiverMobile: order.ReceiverMobile,
		ReceiverArea:   order.ReceiverArea,
		ReceiverDetail: order.ReceiverDetail,
		PayTime:        order.PayTime,
		CancelTime:     order.CancelTime,
		CancelReason:   order.CancelReason,
		CloseTime:      order.CloseTime,
		CloseReason:    order.CloseReason,
		CreatedAt:      order.CreatedAt,
		Items:          make([]dto.AppOrderItemResp, 0, len(items)),
	}
	for _, it := range items {
		out.Items = append(out.Items, dto.AppOrderItemResp{
			ID:         it.ID,
			SPUID:      it.SPUID,
			SKUID:      it.SKUID,
			SPUName:    it.SPUName,
			SKUPicURL:  it.SKUPic,
			Properties: ensureRawJSON(it.SKUProperties),
			Price:      it.Price,
			Count:      it.Count,
			Subtotal:   it.Subtotal,
		})
	}
	return out
}

// AppCancelOrder 取消待支付订单（POST /mall/app/trade/order/:id/cancel）：
// 状态机校验（非待支付一律 409——已支付/已完成/已取消/已关闭）+ 库存回补
// 与状态迁移同事务（spec §3.4「取消/关单回补」）。归属防线：user_id 谓词，
// 跨会员 404。
func (s *Service) AppCancelOrder(ctx context.Context, userID, orderID int64, req *dto.AppCancelOrderReq) error {
	tenantID := mallTenantID(ctx)
	if tenantID == 0 {
		return xerr.Unauthorized("")
	}
	return s.repo.Transaction(ctx, func(tx *mallrepo.Repository) error {
		order, err := tx.FindOrderByID(ctx, orderID)
		if err != nil {
			return err
		}
		if order == nil || order.UserID != userID {
			return xerr.NotFound("订单不存在")
		}
		// 状态机快判（409 文案区分终态与不可取消态；最终裁决是条件 UPDATE）。
		if !CanCancelOrder(order.Status) {
			return xerr.Conflict(orderCancelConflictMessage(order.Status))
		}
		// 条件 UPDATE 认领 0→30（0 行 = 并发改动 → 409）。
		rows, err := tx.ClaimOrderCancel(ctx, order.ID, userID, tenantID, trimString(req.Reason), s.businessNow())
		if err != nil {
			return err
		}
		if rows == 0 {
			return xerr.Conflict("订单状态已变更，请刷新后重试")
		}
		// 库存回补（同形状 stock + ?，与状态迁移同事务；T7 抽出与管理员取消
		// 共用 restoreOrderStock）；0 行 = SKU 行不存在/跨租户，报错整体
		// 回滚——不允许「状态已取消但库存未回补」。软删行可命中（SPU 保存会
		// 软删在途订单引用的旧 SKU——旧式全量替换或增量移除；回补不过滤软删，
		// 见 RestoreSKUStock）。
		return restoreOrderStock(ctx, tx, tenantID, order.ID)
	})
}

// orderCancelConflictMessage 按当前状态给不可取消的 409 文案（对齐状态机
// 注释：已支付/已完成不可取消；已取消/已关闭终态幂等拒绝）。
func orderCancelConflictMessage(status int8) string {
	switch status {
	case model.TradeOrderStatusCanceled:
		return "订单已取消，请勿重复操作"
	case model.TradeOrderStatusClosed:
		return "订单已关闭，无法取消"
	case model.TradeOrderStatusPaid, model.TradeOrderStatusCompleted:
		return "订单当前状态不可取消"
	default:
		return "订单当前状态不可取消"
	}
}

// AppPageMyPointRecords 我的积分流水分页（GET /mall/app/trade/point-records）：
// 复用 T2 的 repo.ListPointRecords（user_id 恒取当前会员——越权谓词；
// biz_type 过滤 ∈ 三类枚举，非法 400）。排序固定 id ASC（重放序，见
// repository.ListPointRecords 注释）。
func (s *Service) AppPageMyPointRecords(ctx context.Context, userID int64, req *dto.AppPointRecordPageReq) ([]model.MemberPointRecord, int64, error) {
	bizType := trimString(req.BizType)
	if bizType != "" {
		if err := ValidatePointBizType(bizType); err != nil {
			return nil, 0, err
		}
	}
	page := web.PageQuery{PageNo: req.PageNo, PageSize: req.PageSize}
	page.Normalize()
	return s.repo.ListPointRecords(ctx, mallrepo.PointRecordFilter{
		UserID:  userID,
		BizType: bizType,
	}, page)
}
