# 完成标准

一批改动算做完，要同时满足：

1. `bash scripts/check.sh` 本机全绿。
2. PR 上的必过检查全绿：gate、check、quality-gates、windows-ci。
3. 按 REVIEW.md 的风险分档完成审查。作者不审自己的代码。
4. 修现场 bug 时，有一个旧代码红、新代码绿的测试。
5. 改到上传或 JFrog 时，附 G-B 测速记录（quality/README.md）；和上一个现场版本的对比在私有仓本机跑。
6. 改到界面时，附浅色和深色截图，同状态、同假数据；控制台零 error。

一个版本算做完，还要：

7. 打包前 antigravity 全量审查一次，无阻塞。
8. 包自报的版本和哈希与清单一致，升级、回退脚本实跑过。
