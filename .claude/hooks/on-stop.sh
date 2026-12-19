#!/bin/bash
# Stop 钩子：检查不过就把失败输出送回给 Claude 继续修，最多 3 次，之后放它停下并说明。
# 只在云端会话（claude --cloud）里跑；本机会话不打扰。项目线程不读本文件，靠 CLAUDE.md 和 CI。
# 写法照官方博客 "Rethinking Claude Code best practices"（2026-12-16）的示例。

[ "$CLAUDE_CODE_REMOTE" = "true" ] || exit 0
cd "$CLAUDE_PROJECT_DIR" || exit 2

# 没改任何文件就不必检查
if git diff --quiet HEAD -- 2>/dev/null && [ -z "$(git status --porcelain 2>/dev/null)" ] \
   && [ "$(git rev-parse HEAD 2>/dev/null)" = "$(git rev-parse '@{u}' 2>/dev/null)" ]; then
  exit 0
fi

if bash scripts/check.sh > /tmp/check.log 2>&1 < /dev/null; then
  rm -f /tmp/check.tries; exit 0
fi

echo try >> /tmp/check.tries
if [ "$(wc -l < /tmp/check.tries)" -gt 3 ]; then
  rm -f /tmp/check.tries
  echo '{"systemMessage": "scripts/check.sh 连续 3 次仍未通过，请向用户说明卡在哪"}'
  exit 0
fi

echo "scripts/check.sh 未通过：" >&2
tail -n 80 /tmp/check.log | tail -c 8000 >&2
echo "如果是检查本身有错或连不上依赖，不要改测试或绕过，直接说出卡在哪。" >&2
exit 2
