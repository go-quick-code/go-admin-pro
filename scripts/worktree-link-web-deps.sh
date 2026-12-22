#!/usr/bin/env bash
# 给前端工作树软链主检出的 web/node_modules，免去每个工作树重复 pnpm install。
#
# 用法（在主检出或任意工作树执行均可）：scripts/worktree-link-web-deps.sh <工作树路径>
# 先例：go-admin-pro-194-member-order-web、go-admin-pro-196-product-level-web。
set -euo pipefail

if [ $# -ne 1 ]; then
  echo "usage: $0 <worktree-path>" >&2
  exit 1
fi

worktree_dir="$(cd "$1" && pwd)"
main_dir="$(git -C "$worktree_dir" worktree list --porcelain | sed -n 's/^worktree //p' | head -1)"
main_modules="$main_dir/web/node_modules"

if [ ! -d "$main_modules" ]; then
  echo "missing $main_modules; run 'make web-install' in the main checkout first" >&2
  exit 1
fi

target="$worktree_dir/web/node_modules"
if [ -e "$target" ] && [ ! -L "$target" ]; then
  echo "$target exists and is not a symlink; refusing to replace" >&2
  exit 1
fi

ln -sfn "$main_modules" "$target"
echo "linked $target -> $main_modules"
