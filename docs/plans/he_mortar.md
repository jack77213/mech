# 计划：HE 巢改为 400 管曲射

## 目标

新增一把可购买的曲射高爆弹：**HE MORTAR RACK**（`wid` 12，`key` `mortar_he`）。它与现有
80 mm HE 火箭巢共用同一套战斗部分（`ap 10 / ad 20 / ed 40 / er 16`），差别在发射方式：
一发 75 mm 迫击炮弹以 200 m/s 沿高抛弹道飞出，落点由**距离档**决定，400 管一个巢。

用户已定的四条：管数 400、保留距离调零且火控走高弧分支、AI 编制不动、新建一把武器
（不改 `WID_ROCKET_HE`）。

## 机制

**弹道**：`kind` 仍是 `bullet`（无推力、无阻力、一条抛物线），因此
`solve_elevation` 的闭式解与 `flight_at` 的积分器严格一致——高弧解不是近似。

**高弧分支**：`Ballistics.solve_elevation` 增加 `high_arc`，取
`atan2(v² + √disc, g·d)` 而不是 `−`。判别式不变，所以低弧能到的点高弧也能到，只是仰角
落在 45° 与仰角上限之间。

**瞄准**：曲射瞄准的是**点**，不是距离。预瞄环圈住一台车时，客户端把该车在数据链上的
跟踪位置随输入发成 `in.ap`（环本身对目视与数据链一视同仁），服务端 `solve_elevation`
对这个点走高弧分支；环没圈住东西时用准星落点，两者都没有时退回距离档 `zr`。瞄点带着
自己的高度，所以打高地不用另算。环本身画在预测位置上：`leadPoint` 两遍（解仰角 → 按
积分器给的飞行时间外推 → 再解），所以环与 `tof` 都是这条弧自己的数。两层迭代（`FireControl.solve` 的视线环）对曲射不适用，
`solve` 走一条直接通道：方位取目标的方位，仰角取 `solve_elevation`，飞行时间取
`flight_at` 到目标距离的值。

**仰角上限**：`WeaponDef.elev_max`（弧度，0 = 沿用 `ZERO_MAX_ELEV`）。这把武器
`1.48`（84.8°）。固定初速 200 m/s 下，档位与仰角的关系是
`R = v²·sin2θ/g`：

| 档 | 仰角 | 飞行时间 |
| --- | --- | --- |
| 500 m | 86.5°（超出 `elev_max`，不可射） | — |
| 1000 m | 82.9° | 40.5 s |
| 2000 m | 75.3° | 39.4 s |
| 3000 m | 66.3° | 37.3 s |
| 4000 m | 50.6° | 31.5 s |

最大射程 `v²/g` = 4077 m，最小约 740 m；**500 m 档打不到**，扳机扣下不发弹，
落点标记按既有的"够不到"规则转红。`life` 45 s 覆盖最长一发（41 s）。

**发射**：400 管一管一发（`rack` 5 × 8 的规则不变，20 × 20 = 400 格），无弹匣、
无备弹、无换弹；`rpm` 600（0.1 s 一发），一个满装 40 秒打完。价格 `cost` 250、`ammo_cost` 0.4，
满装 $410。

**AI**：`AI_LOADOUTS` 不动，机组不会拿到这把武器；`Engage` 若被塞给它，
`solve` 的新通道会给出正确的 `aim_elev`（射程取目标距离）。

## 客户端

* `frontend/src/core/fcs.js`：与 C# 逐行同解——`solveElevation` 加 `highArc`、
  `zeroAt` 读 `wd.high_arc`、`solve` 的直通通道、`leadPoint` 对 `high_arc` 返回目标本身
  （环证明档位打得到那台车，不证明档位与距离对得上）。
* `app/systems/aim.js`：仰角上限取 `wd.elev_max || init.zero.max_elev`；落点标记本来
  就从解出的仰角积分，因此照旧。
* `app/systems/lead.js`：照常画环，曲射臂的环落在目标上。
* `scene/arms.js`：`wd.rack` 分支要排在 `kind === 'bullet'` 的单管分支之前
  （否则这把武器画成 30 mm 炮管），炮口闪光的位置取 `rack.mouth`。
* 弹体按既有的 tracer 画，粗细由 `cal` 75 决定。

已知近似：`launch_geometry` 用炮臂的角算炮口点（曲线弹道在解出仰角之前），
所以弹丸出生于手臂方向 1.2 m 处而非管口；与既有的"零位偏置"是同一类近似，量级
1 m。其他机体上看到的发射巢画在炮臂角度上（`laid` 只解算自己那一台），这是既有权衡。

## 验证

1. `./run_tests.sh` —— `tests/cases/fcs.json` 加两条 `high_arc` 用例（1 km、3 km 静止目标），
   两个宿主逐字段比对。
2. `dotnet.sh run -- --check hit` —— 1000 m 处一辆停放的 APC，五发；
   `InterceptCheck.hits` 的观察窗口对曲射武器放宽到 `36 s + life`（首发等车体转向，
   末发还要飞 40 s）。
3. `./dotnet.sh build` 零警告；`./npm.sh run build`；`./dev.sh range` 手测一轮。

## 文档

`docs/product/rules/weapons.md`（表、管阵表、管数说明）、`systems/firecontrol.md`
（高弧一节）、`rules/economy.md`（价格行）、`docs/product/CHANGELOG.md`（一条），
`MechServer.csproj` 版本 1.56.0。
