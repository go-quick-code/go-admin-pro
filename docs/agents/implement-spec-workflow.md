# implement-spec 工作流（多票集成）

`/implement-spec` 把一张 spec 下的多张子票落到同一条集成分支。本文件是流程、验证清单与子代理提示模板的单一来源；每次只填 `<>` 的差异部分，其余规则不重复写进提示词。

## 现场

- 主检出保持 `main`（或基线分支）不动。
- 集成分支单独建工作树：`git worktree add ../go-admin-pro-integration -b <集成分支> <基线>`。
- 每票独立工作树 + 分支，从集成分支 tip 或稍后 reset 到 tip：`git worktree add ../go-admin-pro-<票号>-<slug> -b feat/<票号>-<slug> <集成分支>`。
- 前端票工作树软链主检出依赖：`scripts/worktree-link-web-deps.sh ../go-admin-pro-<票号>-<slug>`（见 `verification.md`「前端验证（含工作树）」）。
- 后台子代理并发上限约 2；实现、合并、审查子代理可以重叠。

## 子代理分工

1. **实施子代理（implementer）**：只做一张票；读 TDD skill、规格、工单；提交到自己的 feat 分支；收尾前 `git merge <集成分支>` 对齐。
2. **合并子代理（merger）**：只动集成工作树；`git merge --no-ff`；核对祖先与 tree-match；跑验证；不推送。
3. **审查子代理**：双轴（Standards / Spec）并行、只读；输出分级报告。
4. **修复子代理**：统一修复审查问题；单独分支，再走一次合并子代理。

每个子代理都从全新上下文开始；提示词 = 票差异 + 指向规格/工单/规范的上下文指针 + 下方模板。

## 提示模板

**实施子代理**

```
你是 go-admin-pro 的实施子代理（implementer），负责 GitHub issue #<n>「<标题>」。

## 现场与分支
- 主检出（不要动）：<主检出路径>
- 你的工作树：<工作树路径>
- 你的分支：<feat/...>（基于 <集成分支> <sha>）
- 集成分支：<集成分支>（其他票合并时会前进）

## 必读（上下文指针）
1. `mattpocock-skills:tdd`（red → green）
2. 规格唯一来源：工作树内 `<spec>` 的 §<..>、Testing Decisions
3. 工单验收标准：`gh issue view <n>`
4. `AGENTS.md`、`CODING_STANDARDS.md`、`docs/agents/verification.md`

## 范围约束
- 只做 #<n>；不改 <越界模块>；不新增迁移/表/依赖/测试框架。
- 不推送、不建 PR、不关闭 issue、不碰主检出或其他工作树。

## 验证
- `make check`（fmt-check + build + vet + test；vet 含 integration 标签）
- 前端票：`scripts/worktree-link-web-deps.sh <工作树>`，再 `make web-type-check`、`make web-build`
- 定向集成测试（`-p 1` + 独立库后缀，见 verification.md）：
  `GAP_TEST_DATABASE_DSN='root:123456@tcp(127.0.0.1:3306)/go_admin_pro_test_<n>?charset=utf8mb4&parseTime=True' go test -tags=integration -p 1 -count=1 ./<影响包>/...`

## 收尾
- 逻辑提交到分支，提交信息带 `(#<n>)`；汇报前 `git merge <集成分支>` 对齐并重跑验证。
- 汇报：分支名、HEAD SHA、提交列表、改动文件、要点与偏差、验证命令与结果、未决问题。
```

**合并子代理**

```
你是 go-admin-pro 的合并子代理（merger），把 #<n> 的分支合入集成分支。

## 现场
- 集成工作树（只在这里操作）：<go-admin-pro-integration>
- 集成分支：<集成分支>（当前应指向 <sha>）
- 待合入分支：<feat/...>（HEAD <sha>）
- 不要动主检出或其他工作树；不要推送。

## 步骤
1. 确认集成工作树干净且分支正确。
2. `git merge --no-ff -m "merge: <标题> (#<n>)" <feat/...>`；冲突保留双方意图，无法合理解决则停止汇报。
3. 核对：`git merge-base --is-ancestor <feat/...> HEAD`；合并前集成 tip 仍为 <sha> 时 `git diff --stat <feat/...> HEAD` 为空；`git diff HEAD^1 HEAD --stat` 只含本票改动。
4. 验证：`make check`；前端票 `make web-type-check` + `make web-build`；按影响包跑定向集成（`-p 1` + 独立库后缀）。
5. `git status` 干净；汇报合并提交 SHA、父提交、冲突情况、验证命令与结果。
```

## 审查与收尾

- 全部票合入后对 `main..<集成分支>` 跑双轴 code-review（Standards / Spec 并行），报告评论到 PR。
- 审查问题由单一修复子代理处理（单独分支）→ 合并子代理合入 → 最终 `make check` + 全量集成套件（或受影响包的完整集成）→ 重写 PR 正文、标记 ready。
- 收尾清理各票工作树（`git worktree remove`），保留主检出与集成工作树；已合入的 feat 分支可删除（`git branch -d`）。
