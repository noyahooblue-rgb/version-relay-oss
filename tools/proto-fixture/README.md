# proto-fixture：原型同款假数据夹具（UI 对照重拍用）

把设计原型 v2 的假数据灌进一个独立测试实例，使实现界面能与原型在
**同一状态、同一数据**下逐图对照（2026-11-28 为界面对照
而建）。

实例位置：`~/workspace/vr-walk/proto/`（独立子实例，端口 18098，
不动走查实例 vr-walk 的 WALK_* 基线）。服务端二进制由 seed 从当前
分支构建；JFrog 用走查桩（tools/walk 的桩二进制副本）。

## 用法

```sh
python3 seed.py baseline   # 幂等基线：建树/账号/旧版封版/会话并启动
python3 seed.py phase1     # DEMO-USER-B封版 Q4 功能层 → 只传 B → DEMO-USER-A解封
python3 seed.py phase2     # DEMO-USER-A重封 → 污染远端(B 214 文件/C 37 文件) → 慢速桩发任务（在途）
python3 seed.py phase2b    # 同 phase2，另清 A 的远端记录（重拍在途态用）
python3 seed.py lock-demo-user-d  # 把DEMO-USER-D置为已锁定（剩约 12 分钟）
python3 seed.py stop

# 拍摄（需 NODE_PATH 指向 tools/walk/node_modules）
VR_WALK_BASE=http://127.0.0.1:18098 VR_WALK_USER=demo-user-a \
VR_WALK_PASS='Proto#2026zs' VR_PROTO_TOKENS=~/workspace/vr-walk/proto/tokens.json \
VR_SHOTS_OUT=<输出目录> NODE_PATH=../walk/node_modules \
node capture.js unsealed|main|rest|publish2
```

账号密码均为夹具虚构值（见 seed.py）。登录会话的构造方式与原因
（沙箱网络无法从 192.0.2.x 发起真实请求）写在 seed.py 头注释里。
