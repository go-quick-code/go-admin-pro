package repository_test

import (
	"errors"
	"testing"

	mallrepo "github.com/go-quick-code/go-admin-pro/internal/module/mall/repository"
)

// batch_ids_test.go 是 mall 批量 ID 分块规则的纯函数/helper 单测（外部测试
// 包，照 infra/crm/system repository 外部测试先例；issue #190，规格 §4）。
// 不连数据库：只锁固定块大小 500、边界（0/1/500/501/1001 个 ID）分块形状、
// 空集合不触发查询回调、跨块合并结果与错误传播。真实 MySQL 跨块查询语义由
// 集成测试覆盖。

// batchTestIDs 返回 1..n 的连续 ID 序列。
func batchTestIDs(n int) []int64 {
	ids := make([]int64, n)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	return ids
}

// assertSameIDs 断言两个 ID 序列逐项相等（避免依赖测试框架）。
func assertSameIDs(t *testing.T, phase string, got, want []int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s：长度 %d，期望 %d", phase, len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s：第 %d 项 = %d，期望 %d", phase, i, got[i], want[i])
		}
	}
}

// TestBatchIDChunkSize 固定分块大小为 500。
func TestBatchIDChunkSize(t *testing.T) {
	if mallrepo.BatchIDChunkSize != 500 {
		t.Fatalf("BatchIDChunkSize = %d，期望 500", mallrepo.BatchIDChunkSize)
	}
}

// TestChunkIDsBoundaries 边界（0/1/500/501/1001 个 ID）：块数与每块长度
// 符合固定 500 分块，拼接后保持原 ID 序列完整无损。
func TestChunkIDsBoundaries(t *testing.T) {
	cases := []struct {
		name      string
		count     int
		wantLens  []int
		wantFirst int64
		wantLast  int64
	}{
		{"0 个 ID", 0, nil, 0, 0},
		{"1 个 ID", 1, []int{1}, 1, 1},
		{"500 个 ID（恰一块）", 500, []int{500}, 1, 500},
		{"501 个 ID（跨两块）", 501, []int{500, 1}, 1, 501},
		{"1001 个 ID（跨三块）", 1001, []int{500, 500, 1}, 1, 1001},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ids := batchTestIDs(tc.count)
			chunks := mallrepo.ChunkIDs(ids)
			if len(chunks) != len(tc.wantLens) {
				t.Fatalf("块数 = %d，期望 %d", len(chunks), len(tc.wantLens))
			}
			var flat []int64
			for i, chunk := range chunks {
				if len(chunk) != tc.wantLens[i] {
					t.Fatalf("第 %d 块长度 = %d，期望 %d", i, len(chunk), tc.wantLens[i])
				}
				flat = append(flat, chunk...)
			}
			assertSameIDs(t, tc.name+" 拼接结果", flat, ids)
			if tc.count > 0 {
				if chunks[0][0] != tc.wantFirst {
					t.Fatalf("首块首项 = %d，期望 %d", chunks[0][0], tc.wantFirst)
				}
				last := chunks[len(chunks)-1]
				if last[len(last)-1] != tc.wantLast {
					t.Fatalf("末块末项 = %d，期望 %d", last[len(last)-1], tc.wantLast)
				}
			}
		})
	}
}

// TestQueryByIDChunksEmptyDoesNotQuery 空 ID 集合（nil 与零长度）直接返回
// 空结果且不调用查询回调（不产生数据库查询）。
func TestQueryByIDChunksEmptyDoesNotQuery(t *testing.T) {
	for _, ids := range [][]int64{nil, {}} {
		called := false
		got, err := mallrepo.QueryByIDChunks(ids, func(chunk []int64) ([]int64, error) {
			called = true
			return chunk, nil
		})
		if err != nil {
			t.Fatalf("空 ID 集合查询不应报错：%v", err)
		}
		if called {
			t.Fatalf("空 ID 集合不应调用查询回调")
		}
		if len(got) != 0 {
			t.Fatalf("空 ID 集合应返回空结果，实际 %v", got)
		}
	}
}

// TestQueryByIDChunksMergesAcrossChunks 超过 500 个 ID 时按块调用回调并
// 合并所有块的结果（回调按块返回逆序结果，合并后仍含全部 ID——调用方按
// ID 建映射，不依赖返回顺序）。
func TestQueryByIDChunksMergesAcrossChunks(t *testing.T) {
	ids := batchTestIDs(1001)
	var chunkLens []int
	got, err := mallrepo.QueryByIDChunks(ids, func(chunk []int64) ([]int64, error) {
		chunkLens = append(chunkLens, len(chunk))
		if len(chunk) > mallrepo.BatchIDChunkSize {
			t.Fatalf("单块长度 %d 超过 %d", len(chunk), mallrepo.BatchIDChunkSize)
		}
		// 逆序返回，证明合并不依赖单块返回顺序。
		out := make([]int64, len(chunk))
		for i := range chunk {
			out[len(chunk)-1-i] = chunk[i]
		}
		return out, nil
	})
	if err != nil {
		t.Fatalf("跨块查询报错：%v", err)
	}
	if len(chunkLens) != 3 || chunkLens[0] != 500 || chunkLens[1] != 500 || chunkLens[2] != 1 {
		t.Fatalf("回调分块长度 = %v，期望 [500 500 1]", chunkLens)
	}
	if len(got) != len(ids) {
		t.Fatalf("合并结果长度 = %d，期望 %d", len(got), len(ids))
	}
	seen := make(map[int64]bool, len(got))
	for _, id := range got {
		if seen[id] {
			t.Fatalf("合并结果含重复 ID %d", id)
		}
		seen[id] = true
	}
	for _, id := range ids {
		if !seen[id] {
			t.Fatalf("合并结果缺少 ID %d", id)
		}
	}
}

// TestQueryByIDChunksDeduplicatesPreservingFirstOrder 重复 ID 先去重（保持首次
// 出现顺序）再分块：重复 ID 只查询一次（同块重复与跨 500 边界重复均不拆成
// 多块/多行），结果集语义与单次 IN 查询一致（规格 §4）。
func TestQueryByIDChunksDeduplicatesPreservingFirstOrder(t *testing.T) {
	// 同块重复：保序去重，只调用一次查询。
	t.Run("同块重复保序", func(t *testing.T) {
		var chunks [][]int64
		got, err := mallrepo.QueryByIDChunks([]int64{5, 3, 5, 1, 3}, func(chunk []int64) ([]int64, error) {
			chunks = append(chunks, append([]int64(nil), chunk...))
			return chunk, nil
		})
		if err != nil {
			t.Fatalf("查询报错：%v", err)
		}
		if len(chunks) != 1 {
			t.Fatalf("去重后应只调用 1 次查询，实际 %d 次：%v", len(chunks), chunks)
		}
		assertSameIDs(t, "同块去重块内容", chunks[0], []int64{5, 3, 1})
		assertSameIDs(t, "同块去重合并结果", got, []int64{5, 3, 1})
	})

	// 跨 500 边界重复：第 501 项重复首块首个 ID，去重后仅一块，不产生第二次查询。
	t.Run("重复 ID 跨 500 边界只查询一次", func(t *testing.T) {
		ids := append(batchTestIDs(500), 1)
		var chunks [][]int64
		got, err := mallrepo.QueryByIDChunks(ids, func(chunk []int64) ([]int64, error) {
			chunks = append(chunks, append([]int64(nil), chunk...))
			return chunk, nil
		})
		if err != nil {
			t.Fatalf("查询报错：%v", err)
		}
		if len(chunks) != 1 {
			t.Fatalf("跨边界重复去重后应只调用 1 次查询，实际 %d 次：%v", len(chunks), chunks)
		}
		assertSameIDs(t, "跨边界去重块内容", chunks[0], batchTestIDs(500))
		assertSameIDs(t, "跨边界去重合并结果", got, batchTestIDs(500))
	})

	// 重复与新增混合：去重后按唯一 ID 数量分块（1..501 跨两块），第二块只含 501。
	t.Run("跨块仍按唯一 ID 分块", func(t *testing.T) {
		ids := append(batchTestIDs(500), 501, 1, 2, 501)
		var chunks [][]int64
		got, err := mallrepo.QueryByIDChunks(ids, func(chunk []int64) ([]int64, error) {
			chunks = append(chunks, append([]int64(nil), chunk...))
			return chunk, nil
		})
		if err != nil {
			t.Fatalf("查询报错：%v", err)
		}
		if len(chunks) != 2 || len(chunks[0]) != 500 || len(chunks[1]) != 1 || chunks[1][0] != 501 {
			t.Fatalf("去重分块应为 [500, 1] 且第二块为 [501]，实际 %v", chunks)
		}
		assertSameIDs(t, "去重分块合并结果", got, batchTestIDs(501))
	})
}

// TestQueryByIDChunksPropagatesError 任一块查询失败时立即返回 nil + 原错误
// （与单次查询失败语义一致，不吞错、不返回部分结果）。
func TestQueryByIDChunksPropagatesError(t *testing.T) {
	sentinel := errors.New("查询失败")
	calls := 0
	got, err := mallrepo.QueryByIDChunks(batchTestIDs(501), func(chunk []int64) ([]int64, error) {
		calls++
		if calls == 2 {
			return nil, sentinel
		}
		return chunk, nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("应返回原查询错误，实际 %v", err)
	}
	if got != nil {
		t.Fatalf("查询失败应返回 nil 结果，实际 %v", got)
	}
	if calls != 2 {
		t.Fatalf("第二块失败后不应继续查询，实际调用 %d 次", calls)
	}
}
