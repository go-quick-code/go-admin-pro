package repository

import "context"

// batch_ids.go 是 mall 按 ID 批量查询的共享分块规则（issue #190，规格 §4）：
// 全部 6 个按 ID 批量查询（会员等级/商品分类/品牌/会员/SKU/SPU）统一经
// QueryByIDChunks 按固定块大小 500 切分 IN 列表，避免极端规模超过 MySQL
// 占位符上限。每块查询沿用各自原有谓词（租户插件自动追加 tenant_id、
// gorm 软删过滤），跨块结果直接合并——调用方按 ID 建映射，不依赖返回顺序；
// 空 ID 集合不产生任何数据库查询。QueryByIDChunks 先按首次出现顺序对 ID
// 去重再分块：同一 ID 跨 500 边界出现时也只查询一次，结果集语义与单次 IN
// 查询一致（不会因跨块重复返回重复行）。

// BatchIDChunkSize 是 mall 按 ID 批量查询（IN 列表）的固定分块大小。
const BatchIDChunkSize = 500

// ChunkIDs 把 ID 列表按固定分块大小 500 切成连续块；空列表返回 nil。
func ChunkIDs(ids []int64) [][]int64 {
	if len(ids) == 0 {
		return nil
	}
	chunks := make([][]int64, 0, (len(ids)+BatchIDChunkSize-1)/BatchIDChunkSize)
	for start := 0; start < len(ids); start += BatchIDChunkSize {
		end := start + BatchIDChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunks = append(chunks, ids[start:end])
	}
	return chunks
}

// dedupIDs 按首次出现顺序对 ID 去重；空输入返回 nil。
func dedupIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(ids))
	unique := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return unique
}

// QueryByIDChunks 先按首次出现顺序去重 ID、再按 ChunkIDs 分块执行 query 并
// 合并各块结果；空 IDs 直接返回 nil 且不调用 query；任一块失败返回 nil 与该
// 错误。
func QueryByIDChunks[T any](ids []int64, query func(chunk []int64) ([]T, error)) ([]T, error) {
	var all []T
	for _, chunk := range ChunkIDs(dedupIDs(ids)) {
		part, err := query(chunk)
		if err != nil {
			return nil, err
		}
		all = append(all, part...)
	}
	return all, nil
}

// findByIDChunks 按 ID 分块查询模型行 T（mall 全部按 ID 批量查询的共享实现）：
// 复用 QueryByIDChunks 的去重/分块规则，块内走 r.db 既有查询语义（租户插件
// 自动追加 tenant_id、gorm 对含 DeletedAt 模型自动过滤软删）。
func findByIDChunks[T any](ctx context.Context, r *Repository, ids []int64) ([]T, error) {
	return QueryByIDChunks(ids, func(chunk []int64) ([]T, error) {
		var list []T
		err := r.db.WithContext(ctx).Where("id IN ?", chunk).Find(&list).Error
		return list, err
	})
}
