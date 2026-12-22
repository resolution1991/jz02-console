# JZ02V10 指示灯硬件与开发记录

> 本文保留硬件调查与早期 Python 实验记录。主机现已部署独立的 C 灯控服务和 Web 调节页，日常操作、性能数据和系统集成见[灯效与事件接口](灯效与事件接口.md)。请勿在正式服务工作时用实验脚本接管指示灯。

2026 年 12 月 12 日通过 USB ADB 在本机验证。设备树型号为 `jz02v10 4G Modem Stick`，兼容标识为 `thwc,jz02v10` 和 `qcom,msm8916`。系统为 Debian 13.1 ARM64，内核为 `6.17.0-rc6-lkiuyu-compile+`。记录日期按 Mac 计，设备时钟当时显示 12 月 2 日，测试计时均使用单调时钟。

**这台主机能在同一灯孔显示七种常亮色，还能用软件调节三路亮灯时间比例。** 常亮和普通闪烁可以直接交给现有内核，无需改固件或常驻一个灯控程序。连续调光有额外的 CPU 开销和时序误差。

## 从硬件到 Linux

| 通道 | MSM8916 TLMM 引脚 | 设备树节点 | Linux LED 名称 | 上电后内核默认值 |
| --- | --- | --- | --- | --- |
| R 红 | GPIO 8 | `/leds/led-r` | `red:power` | 1 亮 |
| G 绿 | GPIO 6 | `/leds/led-g` | `green:wlan` | 0 灭 |
| B 蓝 | GPIO 7 | `/leds/led-b` | `blue:wan` | 0 灭 |

三路都为高电平有效。运行中设备树的 `gpios` 属性依次给出控制器、引脚偏移和标志位。控制器句柄 `0x49` 指向 `/soc@0/pinctrl@1000000`，三路标志均为 0。通过 `/dev/gpiochip0` 只读查询到的各线路使用者也分别是上表三个名称。这里的编号是控制器内部的偏移。引脚复用为 GPIO 输出、无上下拉，驱动强度配置为 2 mA。该数值不能用于推算灯珠工作电流。未拆机，无法确定发光元件的具体封装、料号及限流电路。[同型号社区设备树](https://github.com/xuxin1955/Actions/blob/114b53bac4bf9a0eb06c3336845d79db5192412c/scripts/msm89xx/target/linux/msm89xx/dts/msm8916-thwc-jz02v10.dts#L6-L57)与本板映射相符。

父节点为 `gpio-leds`，绑定 `leds-gpio`。本机三个 `max_brightness` 均为 1，`trigger` 初始均选中 `[none]`。名称中的 power、wlan、wan 表示预设用途，当前没有绑定对应的自动事件。未发现常驻的 RGB 控制服务。[Linux GPIO LED 驱动](https://github.com/torvalds/linux/blob/v6.17-rc6/drivers/leds/leds-gpio.c#L36-L55)只输出两个电平，[亮度上限为 1](https://github.com/torvalds/linux/blob/v6.17-rc6/drivers/leds/leds-gpio.c#L91-L100)。给 `brightness` 写 128 无法得到半亮。

**只允许操作上表三路。** 同目录的 `sim:sel`、`sim:en`、`sim:sel2`、`sim:en2` 分别占 GPIO 1、20、22、23，控制 SIM 卡选择与使能。`mmc0::` 属于存储控制器。不要遍历目录批量熄灯、解绑整个 `leds-gpio`、导出 GPIO 或用其他驱动抢占引脚。

## 实机验证

### 静态混色

位序固定为 R、G、B。测试从熄灭开始，每个亮色保持 3 秒，再次熄灭后还原。每组分三次读 `brightness` 和 `/sys/kernel/debug/gpio`，八种状态全部一致。现场观察确认发光位置、颜色及顺序均符合预期。

| RGB | 000 | 100 | 010 | 001 | 110 | 011 | 101 | 111 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 灯色 | 灭 | 红 | 绿 | 蓝 | 黄 | 青 | 紫红 | 白 |

### 定时与事件

绿灯选择 `timer`，写 `delay_on=300`、`delay_off=700`，单位毫秒。连续四个周期读到 GPIO 6 高低交替，前三次完整亮段约 320～340 毫秒，包含轮询和调度误差。闪烁由内核维持。结束时把触发器切回 `none` 再恢复原亮度。[Linux LED 类与定时器](https://docs.kernel.org/leds/leds-class.html)

现场还可选 `heartbeat`、`phy0rx`、`phy0tx`、`phy0assoc`、`phy0radio` 等。已通过内核配置、模块文件及 `modprobe --dry-run` 确认 `ledtrig-netdev`、`ledtrig-pattern` 可供加载，本次没有加载或验证它们的联动效果。后续可用 [netdev 触发器](https://github.com/torvalds/linux/blob/v6.17-rc6/Documentation/ABI/testing/sysfs-class-led-trigger-netdev)的 `device_name`、`link`、`rx`、`tx` 表示指定接口的链路与流量。若要表达“已能访问互联网”，应使用实际连通性结果，接口有流量也可能处于断网状态。

### 软件调光

脚本用 5 毫秒周期（目标 200 Hz），在 Debian 本机按单调时钟定时写入三个预先打开的 `brightness` 文件。以橙色目标为例，红色常亮，绿色每周期点亮约 1.25 毫秒，蓝色关闭。以下是第一轮结果。

| 测试 | R/G/B 目标占空比 | 按写入完成时间估算 | 进程 CPU，占一个核 | 跳过的时间段 |
| --- | --- | --- | --- | --- |
| 橙色目标，3 秒 | 100 / 25 / 0 % | 99.99 / 24.79 / 0 % | 7.60% | 0 |
| 粉色目标，3 秒 | 100 / 15 / 40 % | 99.99 / 15.44 / 39.33 % | 11.96% | 0 |
| 红→蓝→红，6 秒 | 全程平均约 50 / 0 / 50 % | 49.97 / 0 / 49.34 % | 11.58% | 286 |

第二轮运行时用独立进程随机间隔抽读 GPIO。第一组 599 次中绿路高电平 140 次（23.4%）。第二组 650 次中绿路高电平 87 次（13.4%）、蓝路 267 次（41.1%）。两组红路始终为高。此轮灯控进程自身分别占单核 2.30% 和 2.68%，不含采样进程。不同运行条件下开销有波动，上表不代表固定资源预算。

“跳过”计的是程序唤醒时已经结束的一段输出时间，一个周期可包含多个时间段。渐变中 1% 占空比对应 50 微秒，普通用户态调度难以稳定覆盖。统计能证明软件改变了各路通断比例，无法代替示波器测频、光学标定或肉眼确认渐变平滑度。占空比也不等同于屏幕 RGB 色值。固定七色适合长期状态指示，软件 PWM 适合短时试色。

## 复现与开发

脚本 [tools/jz02_led.py](../tools/jz02_led.py) 仅依赖 Python 3.10 及以上标准库，板上已有 3.13.5。在项目根目录通过 Mac 的 zsh 运行下列命令，默认只查询。需要预览时将最后一行的 `status` 换成下表参数。

```sh
adb_bin="$HOME/Library/Android/sdk/platform-tools/adb"
stick="${ANDROID_SERIAL:?请先用 adb devices 核对设备并设置 ANDROID_SERIAL}"
workdir=$("$adb_bin" -s "$stick" shell 'mktemp -d /run/jz02-led.XXXXXXXX' | tr -d '\r')
[[ "$workdir" =~ ^/run/jz02-led[.][a-zA-Z0-9]{8}$ ]] &&
  "$adb_bin" -s "$stick" push tools/jz02_led.py "$workdir/jz02_led.py" &&
  "$adb_bin" -s "$stick" shell "python3 -I -B $workdir/jz02_led.py status"
```

| 脚本参数 | 用途 |
| --- | --- |
| `status` | 只读核对通道、引脚、亮度、触发器 |
| `cycle` | 熄灭 2 秒，按表中顺序试七色，每色 3 秒，最后熄灭 1 秒再恢复 |
| `show 011 --seconds 5` | 青色常亮 5 秒 |
| `blink --seconds 5` | 绿灯按 300/700 毫秒闪烁 5 秒 |
| `pwm 100 25 0 --seconds 4` | 按百分比试色，每路范围 0～100 |
| `demo` | 两组固定占空比及红蓝渐变，约 12 秒 |

预览限时，`--seconds` 可选 1～30。操作前检查机型、驱动、设备树、引脚、通道路径和亮度上限。检测到其他触发器会拒绝预览。同一脚本的多个实例通过目录锁互斥。正常退出和 SIGTERM 中断恢复均已实测，恢复后回读三路。SIGKILL、掉电、驱动故障或其他程序同时写入时无法保证恢复。实验完毕在同一个 Mac 终端清理临时副本。

```sh
[[ "$workdir" =~ ^/run/jz02-led[.][a-zA-Z0-9]{8}$ ]] &&
  "$adb_bin" -s "$stick" shell "rm -f $workdir/jz02_led.py && rmdir $workdir"
```

### 接入现有管理台

1. **常亮**。在 Debian 本机以有权限的进程写 `/sys/class/leds/<名称>/brightness`，值为 `0` 或 `1`。应用只传 RGB 三位组合，服务内部按固定白名单转换。三路是独立写入，切色并非原子操作。每次改变后回读。交由内核维持，无需 Web 页面轮询。
2. **闪烁**。将受控通道的 `trigger` 设为 `timer` 后再写两项延时。切回常亮时先设为 `none`。多色同步闪烁宜由同一程序统一调度，三个独立定时器无法保证同相。
3. **权限和状态**。现有 `jz02-console` 以无特权账号运行，且设有 `ProtectKernelTunables=yes`。沿用[模块约定](module-development.md)，由专用 Unix socket 后的受限服务验证调用者、颜色、模式、时间范围并写入固定属性。只给该服务必要的写权限，保留 Web 主进程的隔离。配置预览到期恢复，正式状态由开机或网络事件触发应用。触发器与手动颜色应由同一处管理。
4. **长期连续调光**。目前 `/sys/class/pwm` 为空，PM8916 PWM 节点为 `disabled`，GPIO 6/7/8 的运行中复用表没有 PWM 选项。内核虽启用了 `CONFIG_LEDS_CLASS_MULTICOLOR`，这三路未导出 [multi_index 和 multi_intensity](https://docs.kernel.org/leds/leds-class-multicolor.html)。若后续确需平滑呼吸或任意调色，可评估 [pwm-gpio](https://github.com/torvalds/linux/blob/v6.17-rc6/drivers/pwm/pwm-gpio.c) 高精度定时器配合 [pwm-leds-multicolor](https://github.com/torvalds/linux/blob/v6.17/Documentation/devicetree/bindings/leds/leds-pwm-multicolor.yaml)。本机 `CONFIG_PWM_GPIO`、`CONFIG_LEDS_PWM_MULTICOLOR` 均未启用。该路线需另构内核、核验 GPIO 支持非睡眠访问、调整设备树中三个灯的归属与 pinctrl 并保留 SIM 定义，尚未实施。

本次结束时三路恢复为 `100`，触发器全为 `none`。四路 SIM 控制值和测试前一致。没有安装常驻程序、改写启动配置、替换内核或部署管理台模块。
