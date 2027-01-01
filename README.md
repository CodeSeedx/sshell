# sshell

`sshell` 是一个常驻后台的 SSH 连接管理工具。首次执行命令时，它会自动启动本地守护进程；守护进程负责保存已认证的 SSH 连接、发送保活请求，并在连接失效后自动重连。后续 CLI 调用通过本机认证接口复用这些连接，因此不必每次都重新握手和认证。

它适合这类场景：

- 频繁对同一台（或几台）服务器执行命令，不想每次等待 SSH 握手；
- 需要在远端跑长时间任务，然后随时回来查看输出；
- 需要在本地和远端之间可靠地传文件，包括大文件的断点续传和整目录传输。

---

## 目录

- [安装](#安装)
- [快速开始](#快速开始)
- [命令参考](#命令参考)
  - [connect](#connect--建立连接)
    - [首次连接的主机信任](#首次连接的主机信任)
  - [exec](#exec--执行命令)
  - [jobs / attach / cancel](#jobs--attach--cancel--后台任务)
  - [cp](#cp--传输文件)
  - [list](#list--status--查看连接)
  - [disconnect](#disconnect--断开并删除配置)
  - [stop](#stop--停止守护进程)
  - [daemon](#daemon--守护进程入口)
- [退出码](#退出码)
- [常见任务](#常见任务)
- [深入说明](#深入说明)
- [故障排查](#故障排查)
- [安全说明](#安全说明)
- [状态文件](#状态文件)

---

## 安装

需要 Go 1.25 或更高版本从源码构建：

```shell
go build -o bin/sshell ./cmd/sshell
```

Windows 下输出改为 `bin/sshell.exe`：

```shell
go build -o bin/sshell.exe ./cmd/sshell
```

安装到 `PATH`（Linux / macOS）：

```shell
sudo install -m 0755 bin/sshell /usr/local/bin/sshell
```

Windows 下把 `bin\sshell.exe` 复制到 `PATH` 里的任意目录即可。

项目为纯 Go 实现（`CGO_ENABLED=0`），可以直接交叉编译出单二进制发布：

```shell
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -o dist/sshell-linux-amd64   ./cmd/sshell
GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -o dist/sshell-darwin-arm64  ./cmd/sshell
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o dist/sshell-windows.exe   ./cmd/sshell
```

支持 Windows、Linux 和 macOS。

### 自动构建与发布

仓库通过 GitHub Actions 自动测试、交叉编译并发布：

- **CI**（`.github/workflows/ci.yml`）：推送到 `main` 或提交 pull request 时，运行 `gofmt` 检查、`go vet`、`go test -race`，并交叉编译全部发布目标。
- **Release**（`.github/workflows/release.yml`）：推送 `v*` 标签（例如 `v0.1.0`）时，先运行测试，再交叉编译并创建 GitHub Release，上传各平台归档和 `SHA256SUMS`。

发布一个新版本：

```shell
git tag v0.1.0
git push origin v0.1.0
```

也可以在 GitHub Actions 页面手动运行 **Release** 工作流，填写已存在的标签。带连字符的标签（如 `v0.2.0-rc.1`）会创建预发布版本。归档命名如下：

| 归档 | 平台 |
| --- | --- |
| `sshell-linux-amd64.tar.gz` | Linux x86-64 |
| `sshell-linux-arm64.tar.gz` | Linux ARM64 |
| `sshell-darwin-amd64.tar.gz` | macOS Intel |
| `sshell-darwin-arm64.tar.gz` | macOS Apple Silicon |
| `sshell-windows-amd64.zip` | Windows x86-64 |
| `sshell-windows-arm64.zip` | Windows ARM64 |

每个归档包含对应平台的 `sshell`（Windows 为 `sshell.exe`）和 `README.md`。构建时会把标签版本（去掉前缀 `v`）写入 `sshell version`。发布需要工作流具备 `contents: write` 权限，已在工作流中声明。

---

## 快速开始

五步走完一条完整的工作流。

### 1. 建立连接

```shell
sshell connect prod deploy@example.com
```

`prod` 是你给这条连接起的名字（之后所有命令都用它）。默认使用 `~/.ssh/id_ed25519`、`~/.ssh/id_ecdsa` 或 `~/.ssh/id_rsa`，并按 `~/.ssh/known_hosts` 校验服务器身份。使用未加密私钥、默认私钥或 SSH Agent 建立的连接会保存配置，daemon 重启后自动恢复。

### 2. 执行命令

```shell
sshell exec prod uname -a
sshell exec prod "cd /srv/app && git log --oneline -5"
```

每条命令都是新的 SSH channel，因此 `cd` 不会跨命令保留——把它和后续命令写在一起，用引号包住。

### 3. 启动后台任务

```shell
sshell exec --detach prod "cd /srv/app && ./deploy"
# started job 3f2a91c4d8e0b7a1

sshell jobs
sshell attach 3f2a91c4d8e0b7a1
```

`--detach` 立即返回任务 ID。CLI 退出或断开网络都不会影响任务；`attach` 会从头回放已有输出，如果任务还在跑就继续实时跟随。

### 4. 传文件

```shell
sshell cp ./artifact.tar.gz prod:/srv/releases/artifact.tar.gz
sshell cp prod:/var/log/app.log ./app.log
sshell cp -r --exclude .git --exclude "*.log" ./project prod:/srv
```

### 5. 收尾

```shell
sshell list          # 查看所有连接状态
sshell disconnect prod   # 断开并删除保存的配置
sshell stop          # 停止守护进程
```

---

## 命令参考

### `connect` — 建立连接

```
sshell connect [options] NAME [USER@]HOST[:PORT]
```

`NAME` 是连接名，只能包含字母、数字、`.`、`_`、`-`，长度 1–64。`USER@` 和 `:PORT` 都可省略；`USER@` 也可以用 `--user` 指定，端口默认 22。IPv6 地址写成 `[::1]:22`。

| 选项 | 说明 |
| --- | --- |
| `-i`, `--identity PATH` | 指定私钥。省略时按 `id_ed25519` → `id_ecdsa` → `id_rsa` 依次尝试 |
| `--user USER` | 指定 SSH 用户（优先于 `USER@HOST` 里的用户名） |
| `--known-hosts PATH` | 指定 known_hosts 文件，默认 `~/.ssh/known_hosts` |
| `--accept-new` | 首次连接时自动记录未知主机密钥，之后严格校验（见[首次连接的主机信任](#首次连接的主机信任)） |
| `--insecure` | 跳过主机密钥校验，**仅用于可信的临时测试环境** |
| `--password` | SSH 密码：可省略值直接交互读取（`--password`，不出现在进程参数里），或用 `--password=secret` 显式指定（注意：显式指定的密码会出现在进程参数/进程列表中） |
| `--ask-passphrase` | 从终端安全读取私钥口令 |
| `--no-save` | 本次连接不写入配置文件，daemon 停止后失效 |
| `--save-password` | 把密码保存到系统密钥环（见[安全说明](#安全说明)），daemon 重启后自动恢复连接时无需再输密码；隐含保存连接配置 |

示例：

```shell
# 指定私钥和端口
sshell connect --identity ~/.ssh/prod_ed25519 prod deploy@example.com:2222

# 加密私钥
sshell connect --identity ~/.ssh/prod_ed25519 --ask-passphrase prod deploy@example.com

# 密码认证（交互输入，安全）
sshell connect --password prod deploy@example.com

# 密码认证（显式指定，适合脚本；注意密码会出现在进程参数里）
sshell connect --password='s3cret' prod deploy@example.com

# 在完全可信的机器上，把密码保存到系统密钥环，daemon 重启后免密重连
sshell connect --password='s3cret' --save-password prod deploy@example.com

# 使用 SSH Agent（无需任何凭据参数）
sshell connect prod deploy@example.com

# 临时连接，不保存
sshell connect --no-save staging deploy@staging.example.com
```

**保存规则**：使用密码或私钥口令建立的连接不会保存；`--no-save` 显式禁用保存。用临时方式重连一个已保存的名字**不会**删除原有配置——只有 `disconnect` 才会。`--save-password` 是例外：它会持久化这条连接，并把密码存进系统密钥环（Windows Credential Manager / macOS Keychain / Linux Secret Service），重启 daemon 后仍能自动重连。该开关只对密码认证生效，不能与 `--identity` 或 `--no-save` 组合使用。

**认证方式**：私钥、加密私钥、SSH Agent、密码都会尝试。Windows 原生 OpenSSH Agent 会自动通过命名管道 `\\.\pipe\openssh-ssh-agent` 连接（也可用 `SSH_AUTH_SOCK` 覆盖）。

### 首次连接的主机信任

连接一台不在 `known_hosts` 里的主机时，`sshell` 会像 OpenSSH 一样先停下来确认，而不是直接报错。守护进程没有终端，因此提示发生在命令行进程里：打印主机名与 `SHA256:` 指纹后，询问 `Are you sure you want to continue connecting (yes/no/[fingerprint])?`。回答 `yes`（或直接输入打印出来的指纹）会把该主机密钥**追加**到 known_hosts（0600/保留原权限，原子写入）并自动重连；回答其它内容则拒绝连接。

```text
The authenticity of host '103.71.69.253:52586' can't be established.
ED25519 key fingerprint is SHA256:9r7e7ODLvUbQ2... (host key)
Are you sure you want to continue connecting (yes/no/[fingerprint])? yes
connected prod -> 103.71.69.253:52586 (saved)
```

脚本或 CI 场景没有终端：`sshell` 直接失败并给出出路——用 `ssh-keyscan` 预置密钥，或用 `--accept-new` 在首次连接时自动记录：

```shell
# 非交互地预置主机密钥
ssh-keyscan -p 52586 103.71.69.253 >> ~/.ssh/known_hosts
# 或首次连接自动接受（仅首次，之后严格校验）
sshell connect --accept-new prod 103.71.69.253:52586
```

`--accept-new` 等价于 ssh/git 的 `StrictHostKeyChecking=accept-new`：只在密钥**未知**时记录一次，之后每次连接都严格校验，不会掩盖密钥变更。如果主机密钥**变了**（已知的主机换了一把密钥，可能是 MITM），`sshell` 一律拒绝并提示用 `ssh-keygen -R '<host>'` 清除旧条目后重试，绝不自动接受。`--accept-new` 不能与 `--insecure` 组合（`--insecure` 跳过所有校验，见[安全说明](#安全说明)）。

### `exec` — 执行命令

```
sshell exec [--timeout DURATION] [--detach] NAME COMMAND...
```

| 选项 | 说明 |
| --- | --- |
| `--timeout DURATION` | 限制远端命令运行时间，最大 24h |
| `--detach` | 在 daemon 内作为后台任务运行，立即返回任务 ID |

`COMMAND...` 的多个参数会用空格拼接成一条命令，因此需要 shell 语法时必须加引号：

```shell
# 拼接为 "ls -la /srv"
sshell exec prod ls -la /srv

# 需要重定向 / && / 变量展开时，整体加引号
sshell exec prod "cd /srv/app && ./healthcheck"

# 超时 30 秒
sshell exec --timeout 30s prod "cd /srv/app && ./healthcheck"

# 后台运行
sshell exec --detach --timeout 10m prod "./batch-job"
```

输出会实时转发 stdout 和 stderr 并保留远端退出码。本地按 Ctrl-C 中断 `exec` 会连带终止远端命令（退出码 130）。

`--timeout` 计时从远端命令成功启动后开始，不含建连时间；最大 24h，小于一秒的值向上取整到下一秒。详见[运行超时](#运行超时)。

### `jobs` / `attach` / `cancel` — 后台任务

```
sshell jobs              # 按启动时间列出任务
sshell attach JOB_ID     # 从头回放输出，运行中则继续跟随
sshell cancel JOB_ID     # 取消任务
```

`jobs` 输出示例：

```
ID                CONNECTION  STATUS      STARTED              OUTPUT     COMMAND
3f2a91c4d8e0b7a1  prod        running     2026-09-25 15:04:11  12698 B    cd /srv/app && ./deploy
a1b2c3d4e5f60718  prod        exited (0)  2026-09-25 15:00:02  1204 B     uname -a
```

`STATUS` 可取 `running`、`exited`、`failed`、`timed_out`、`canceled`；已退出的任务会在括号里带上远端退出码。`OUTPUT` 是已记录的输出字节数，被截断时带 `+`（例如 `67108864 B+`）。`COMMAND` 中过长的命令会截断为 71 个字符加省略号。

`attach` 的退出码即任务结果：正常完成返回远端退出码，超时返回 `124`，被 `cancel` 返回 `130`。重复 `attach` 会再次从头回放。**本地中断 `attach` 只停止本次查看，任务继续运行**（这种情况返回 `0`）。

限制：每个任务最多保留 64 MiB 输出（超出后继续排空远端输出，但本地标记截断）；daemon 最多保留 256 个任务，超限时优先清理最早完成的任务，若 256 个任务仍在运行则拒绝启动新任务。任务和输出仅在当前 daemon 生命周期内有效，`sshell stop` 会取消仍在运行的任务并删除临时输出。

### `cp` — 传输文件

```
sshell cp [options] SOURCE DESTINATION
```

用 `NAME:REMOTE_PATH` 标记远端端点，**源和目标中必须恰好有一个是远端**：

```shell
sshell cp LOCAL_PATH            NAME:REMOTE_PATH    # 上传
sshell cp NAME:REMOTE_PATH      LOCAL_PATH          # 下载
```

| 选项 | 说明 |
| --- | --- |
| `--timeout DURATION` | 限制整个传输（含连接恢复），最大 24h，超时退出码 `124` |
| `--force` | 不询问直接覆盖目标 |
| `--resume` | 续传中断的单文件传输 |
| `-r`, `--recursive` | 以流式归档传输整个目录 |
| `--exclude PATTERN` | 排除规则，可重复 |
| `--links STRATEGY` | 符号链接策略：`skip`（默认）或 `preserve` |

**覆盖行为**：默认不覆盖已有目标。在交互终端会询问确认；非交互环境必须显式传 `--force`。上传覆盖时先写远端同目录临时文件，服务器支持 OpenSSH `posix-rename` 扩展时原子替换；下载始终先写目标目录内权限受限的临时文件，完整接收并刷新后才安装到最终路径。

**单文件示例**：

```shell
sshell cp ./artifact.tar.gz prod:/srv/releases/artifact.tar.gz
sshell cp prod:/var/log/app.log ./app.log
sshell cp --timeout 5m --force ./config.json prod:/etc/app/config.json
sshell cp --resume ./large-image.tar prod:/srv/large-image.tar
```

**目录传输示例**：

```shell
# 递归上传，排除 .git 和所有 .log
sshell cp -r --exclude .git --exclude "*.log" ./project prod:/srv

# 递归下载并保留安全的相对符号链接
sshell cp -r --links preserve prod:/srv/project ./backup

# 目录覆盖（先建临时树，再替换，可回滚）
sshell cp -r --force ./project prod:/srv
```

目录传输把整棵树编码为一个流式 tar，通过单个 SFTP session 传输，不会在内存中保存完整目录。`--exclude` 按相对于源目录的斜杠路径或 basename 匹配 Go glob，例如 `.git`、`*.log`、`build/*`。递归模式最多处理 100000 个目录条目。

`--links skip` 跳过符号链接；`--links preserve` 只保留目标仍位于传输根目录内的相对链接，绝对链接、卷标路径和逃逸根目录的 `..` 链接会被**拒绝并报错**（不是静默跳过）。归档解包还会拒绝绝对路径、路径逃逸、重复条目以及符号链接下的子条目。

**不支持**：远端到远端复制；`--resume` 与 `-r` 同时使用（`--resume` 仅支持单个普通文件）。Windows 的 `C:\path\file` 驱动器路径会正确识别为本地路径。

在终端运行时，进度、已传输字节数和速率写入 stderr；stdout 只打印最终结果，重定向或脚本调用不会产生动态进度行。

### `list` / `status` — 查看连接

```
sshell list
```

`status` 是 `list` 的别名。输出示例：

```
NAME      TARGET              STATE        LAST USED
prod      deploy@example.com  connected    2026-09-25 15:04:11
stage     deploy@stage.com    saved        2026-09-25 14:20:00
                                    error: dial tcp: connection refused
```

`TARGET` 列实际显示为 `USER@HOST:PORT`。`STATE` 含义：

| 值 | 含义 |
| --- | --- |
| `connected` | 当前有活跃的 SSH transport |
| `saved` | 有保存的配置，但当前未连接（daemon 会在后台重试） |
| `reconnecting` | 正在尝试建立连接 |

恢复失败的连接会额外打印一行 `error:`。daemon 启动时会立即在后台尝试重连已保存的连接，因此暂时不可达的服务器仍会出现在列表里，后续 `exec` 会再次尝试。

### `disconnect` — 断开并删除配置

```
sshell disconnect NAME
```

同时断开当前连接**并删除**保存的配置。

### `stop` — 停止守护进程

```
sshell stop
```

停止 daemon；仍在运行的后台任务会被取消，临时输出目录会被删除。daemon 未运行时直接返回 `0` 并提示 `daemon is not running`。

### `daemon` — 守护进程入口

```
sshell daemon [--state PATH]
```

CLI 首次需要时会自动以 `sshell daemon --state <状态文件>` 拉起它，一般无需手动运行。手动运行时可通过 `--state` 指定状态文件。

### `version` / `help`

```shell
sshell version    # 也可写 --version / -v
sshell help       # 也可写 --help / -h
```

---

## 退出码

| 退出码 | 含义 |
| --- | --- |
| `0` | 成功 |
| `1` | 运行错误（连接失败、传输失败、远端不可达等） |
| `2` | 命令行用法错误（参数缺失、选项非法） |
| `124` | 超时（`exec --timeout`、`cp --timeout`、`attach` 的任务超时） |
| `130` | 被取消：`exec` 被本地中断，或 `attach` 的任务被 `cancel` |
| 其他 | `exec` / `attach` 直接返回远端的退出码（0–255） |

```shell
if sshell exec prod "test -f /srv/ready"; then
  echo "ready"
fi

sshell exec --timeout 30s prod ./healthcheck || echo "exit=$?"
```

`attach` 是唯一一个「本地中断返回 0」的命令——因为中断只影响查看，不代表任务失败。

---

## 常见任务

### 部署一个文件并重启服务

```shell
sshell cp --force ./app.tar.gz prod:/srv/releases/app.tar.gz
sshell exec prod "cd /srv && tar xzf releases/app.tar.gz"
sshell exec --timeout 60s prod "sudo systemctl restart app"
sshell exec prod "systemctl is-active app"
```

### 跑一个长任务，稍后回来查看

```shell
sshell exec --detach --timeout 2h prod "cd /srv && ./migrate.sh"
# started job 3f2a91c4d8e0b7a1

# 干别的事……
sshell exec prod uname -a
sshell cp prod:/var/log/app.log ./app.log

# 回来看进度
sshell jobs
sshell attach 3f2a91c4d8e0b7a1
```

### 备份远端目录到本地

```shell
sshell cp -r --links preserve prod:/srv/project ./backup-20260925
```

### 上传代码，排除构建产物

```shell
sshell cp -r --exclude .git --exclude node_modules --exclude "*.log" ./project prod:/srv
```

### 大文件传输中断后续传

```shell
sshell cp --resume ./dataset.tar prod:/data/dataset.tar
# 网络断了……
sshell cp --resume ./dataset.tar prod:/data/dataset.tar
# uploaded .../dataset.tar -> prod:/data/dataset.tar (4.2 GiB, resumed from 1.8 GiB)
```

下载同理，本地会保留 `.sshell-resume-*` 断点文件，下次同样加 `--resume` 即可。

### 在脚本里使用

非交互环境下不会弹出确认提示，覆盖目标必须显式传 `--force`：

```shell
#!/bin/sh
set -e
sshell cp --force ./build/app prod:/srv/app
sshell exec --timeout 5m prod "systemctl restart app"
```

要指定另一份状态文件（例如让不同项目用独立 daemon），设置环境变量：

```shell
SSHELL_STATE=/tmp/proj-a/daemon.json sshell connect prod deploy@example.com
SSHELL_STATE=/tmp/proj-a/daemon.json sshell exec prod uname -a
```

---

## 深入说明

### 流式输出

远程命令开始后，daemon 会把 stdout 和 stderr 分别编码成二进制帧并立即刷新到 CLI。CLI 收到一帧就写入本地对应的 stdout 或 stderr，不需要等待命令结束，也不会在 daemon 中缓存完整输出。

命令结束时会发送独立的 exit 帧，CLI 使用其中的状态码作为自身退出码。连接中断或命令超时时发送对应的终止帧，已经到达的输出仍然保留。

单个数据帧最大 64 KiB，大块输出自动拆分，因此可以安全处理持续日志和较大输出。stdout 与 stderr 始终写入不同的本地文件描述符；两个独立流之间的精确字节级先后顺序不作保证。

### 运行超时

`--timeout` 使用 Go duration 格式（`500ms`、`30s`、`2m`、`1h`），计时从远程命令成功启动后开始，不包含建立或重新建立 SSH 连接的时间。默认不限时，最大 24h。协议按整秒传递限制，小于一秒或含毫秒的值向上取整到下一秒。

超时后 daemon 会尝试向该 SSH session 发送 `SIGKILL` 再关闭命令 channel。正常清理最多等待 250ms；如果服务端或网络无响应，会废弃并关闭整个 SSH transport，再最多等待 250ms，保证超时调用不会无限卡住。之后：

- 停止等待远程命令；
- 保留并输出超时前已收到的 stdout 和 stderr；
- 在终端显示 `sshell: remote command timed out after 30s`；
- CLI 返回退出码 `124`。

SSH signal 和 channel 关闭可以终止正常的前台命令及其 shell 会话。但主动使用 `nohup`、双重 fork、systemd 或其他方式脱离 SSH session 的远程进程可能继续运行——这类任务应由远程进程管理器负责终止。

只有在远端不响应 session 关闭时才会关闭共享 transport；这种异常情况下，同一连接上并行执行的其他命令也会中断。连接记录仍会保留，下一次执行会自动重连。

### 连接复用语义

守护进程运行期间复用的是 SSH transport。每次 `sshell exec` 都在现有 transport 上创建新的 SSH channel，因此认证和握手可以复用，但 **shell 状态不会跨命令保留**：

```shell
sshell exec prod "cd /srv"        # 不生效：下一条命令仍从 home 开始
sshell exec prod "cd /srv && ls"  # 正确写法
```

环境变量、工作目录、shell 函数、后台进程都不会跨命令延续。如果需要保留完整交互状态，更适合使用远端 `tmux`，或实现带可靠命令分帧协议的持久 shell channel。

### 连接配置持久化

可自动恢复的连接配置保存在 `connections.json`，内容仅包括连接名称、目标、用户、私钥路径、known_hosts 路径、主机密钥校验选项以及 `password_saved` 布尔标记。密码、私钥口令以及解析后的私钥**不会**写入该文件。

使用 `--save-password` 时，密码保存在系统密钥环（或可选的加密文件后端），`connections.json` 只记录一个布尔标记，从不写明文或密文。daemon 启动时从密钥环取回密码填进连接请求，进程内存中持有直到连接断开或 daemon 停止。

daemon 启动时会注册已保存的连接并立即在后台尝试重新建立 transport。如果服务器暂时不可达，配置仍会显示在 `sshell list` 中，后续 `sshell exec` 会再次尝试连接。

为了支持运行期间重连，使用密码或口令建立的临时连接，其解析后的认证方法会留在 daemon 内存中，直到连接断开或 daemon 停止。

### 断点续传

**上传续传**：中断时远端会保留带来源标识和总大小的专用隐藏临时文件（`.sshell-resume-*.part` 与同名 `.json`）。下次运行同一条命令时先查询远端实际落盘偏移，只发送剩余字节，完成后原子安装到目标路径。来源标识由文件名、大小和修改时间计算。

> ⚠️ 因此，如果源文件被**原地改写且保留了同样的大小与 mtime**，续传会把新内容拼接到旧前缀上。修改过源文件后请重新开始传输（不加 `--resume`，或先转存为一个新文件名）。

**下载续传**：中断时本地目标目录会保留 `.sshell-resume-*.part` 和对应 JSON 元数据。只有连接名、远端路径、文件大小和修改时间全部匹配时才尝试续传，否则丢弃由 sshell 创建的旧断点并重新开始。来源不明或元数据损坏的同名临时状态不会被自动覆盖。

下载续传还会计算本地已保留前缀的 SHA-256，并让 daemon 在同一个远端文件句柄上读取并校验对应前缀——即使远端文件在同一秒内被改写且大小不变，也不会把新文件尾部拼到旧文件前缀上。前缀不匹配时，CLI 会删除旧断点并在同一次调用中自动从零下载。

为保证正确性，续传时远端前缀会被额外读取一次，因此会产生与已保留字节数相当的读取和网络开销。同一目标的断点状态还受跨进程文件锁保护，避免两个 CLI 同时写入。

续传成功后会删除元数据并原子安装最终文件。失败、超时或 CLI 中断时会保留断点并提示重新使用 `--resume`；不带 `--resume` 的普通传输仍按原有规则清理临时文件。

> 升级二进制后，如果旧 daemon 仍在运行且不支持续传端点，CLI 会提示先运行 `sshell stop`，随后重试原命令即可启动新版 daemon。

### 目录传输的中断与残留

递归覆盖不会合并两棵目录树，而是先完整创建临时树，再把原目标移动为同级备份、安装新树并删除备份；安装失败会尝试回滚原树。

正常错误会清理临时内容；但如果为了处理无响应服务器而强制关闭 transport，远端可能遗留名称包含 `.sshell-*.part` 的隐藏临时目录，可在确认没有传输运行后手动删除。

如果远端在 SFTP 握手或读写期间无响应，超时处理会关闭该具名连接当前共享的 SSH transport 来保证调用有界返回；同一瞬间复用该 transport 的其他命令或传输也可能中断，下一次操作会自动重连。

---

## 故障排查

**`connection "prod" does not exist`**
连接名不存在或拼写错误。用 `sshell list` 查看当前有哪些连接。注意连接和配置只在同一个状态目录下可见，检查 `SSHELL_STATE` 是否一致。

**`daemon did not become ready: ...`**
daemon 启动失败。查看状态目录下的 `daemon.log`（见[状态文件](#状态文件)）。常见原因是状态目录不可写，或 8 秒内未能就绪。

**`no SSH credentials found; use --identity or --password`**
没有找到可用的认证方式。指定 `--identity`、使用 `--password`，或确认 SSH Agent 正在运行（Windows 上确认 OpenSSH Authentication Agent 服务已启动）。

**`identity ... is encrypted; add --ask-passphrase`**
私钥有口令，需要加 `--ask-passphrase`。

**`load known_hosts ...` / 主机密钥校验失败**
服务器不在 `known_hosts` 中，或指纹变了。首次连接的主机应走[首次连接的主机信任](#首次连接的主机信任)（交互确认或 `--accept-new`）；指纹变了说明主机密钥已更换——先确认这是预期的服务器，再用 `ssh-keygen -R '<host>'` 清除旧条目后重连。确属临时测试环境时才用 `--insecure`（**不要**在生产使用）。

**命令超时退出码 124，但远端进程还在跑**
用 `nohup`、双重 fork、systemd 等方式脱离 SSH session 的进程不会随 channel 关闭而终止。这类任务应由远程进程管理器负责。普通前台命令会被 `SIGKILL` 终止。

**`another transfer is already active for this destination`**
同一个远端目标和连接上已有传输在进行。等它结束，或确认没有僵尸传输后重试。

**`destination "..." already exists; use --force to overwrite`**
非交互环境下目标已存在。加 `--force`，或在交互终端里回答 `y`。

**`remote source changed before resumed download`**
远端文件在续传前被改动了（大小或 mtime 不匹配）。不加 `--resume` 重新下载即可。

**`local partial file "..." has no matching sshell metadata; move or remove it first`**
本地有 `.part` 文件但元数据丢失。移动或删除该 `.part` 文件后重试——sshell 不会自动覆盖来源不明的临时文件。

**`sshell stop` 后任务查不到了**
后台任务和输出仅在当前 daemon 生命周期内有效。daemon 重启后不能再查询或附加旧任务。

**Windows 上 `C:relative\path` 被当作远端连接名**
`NAME:PATH` 语法中的连接名与「驱动器相对路径」（如 `C:foo.txt`，不带反斜杠）存在歧义，后者会被解析成连接名 `C`。请使用带根目录的绝对路径 `C:\foo\bar`，或改用相对路径 `.\bar`。

---

## 安全说明

- 守护进程只监听 `127.0.0.1` 的随机端口。
- 每次启动生成 256 位随机令牌；端口、PID 和令牌保存在用户配置目录，文件权限受限。
- 所有 CLI 请求都需携带该令牌，daemon 侧使用恒时比较校验。
- 默认必须通过 `known_hosts` 验证服务器身份；首次连接的主机经用户确认（或 `--accept-new`）写入后，**后续每次连接仍严格校验**，密钥变更会作为可能的 MITM 被拒绝。
- `--insecure` 会禁用主机密钥验证，只应在可信的临时测试环境使用。
- 密码和私钥口令不会写入磁盘；使用密码或口令建立的连接默认不会保存，解析后的认证方法会留在守护进程内存中，直到连接断开或守护进程停止。
- `--save-password` 只在**完全信任的机器**上使用：密码保存在系统密钥环（Windows Credential Manager / macOS Keychain / Linux Secret Service），`connections.json` 只记布尔标记。`disconnect` 会同时删除密钥环条目和配置。
- Linux 无桌面（无 Secret Service 服务）时，默认**拒绝保存**而不是降到明文；需要时可用 `SSHELL_FILE_KEYRING=1` 启用加密文件后端（AES-256-GCM，主密钥与密文同放一个 0600 文件，仅防同机其他用户的随手读取，**弱于系统密钥环**，仅适用于 headless Linux 应急）。
- 后台任务输出保存在权限受限的临时文件中，正常停止时删除。
- 执行输出采用有界分帧转发，不会随命令总输出量持续占用 daemon 内存。
- 递归归档的解包会拒绝绝对路径、路径逃逸、重复条目、符号链接下的子条目，以及逃逸传输根目录的符号链接目标。

---

## 状态文件

默认状态目录由 `os.UserConfigDir()` 决定：

| 平台 | 默认位置 |
| --- | --- |
| Windows | `%AppData%\sshell` |
| Linux | `$XDG_CONFIG_HOME/sshell` 或 `~/.config/sshell` |
| macOS | `~/Library/Application Support/sshell` |

目录内容：

| 文件 | 用途 |
| --- | --- |
| `daemon.json` | CLI 发现 daemon 和认证所需的信息（地址、PID、令牌、启动时间） |
| `connections.json` | 无敏感字段的连接配置（最多含 `password_saved` 布尔标记） |
| `daemon.log` | 后台进程日志 |
| `.lock` | 跨进程单实例锁 |
| `.startup.lock` | 启动协调锁 |
| `.jobs-*` | 运行期间的临时后台任务输出目录，正常停止时删除 |
| `secrets/secretring.json` | 仅当启用 `SSHELL_FILE_KEYRING=1`：加密文件密钥环（AES-256-GCM，0600 权限） |

`.lock` 和 `.startup.lock` 在 daemon 停止后仍会保留，但其中不保存凭据。

设置 `SSHELL_STATE` 可以指定另一份状态文件（例如让不同项目使用独立的 daemon）：

```shell
SSHELL_STATE=/path/to/daemon.json sshell list
```

其他环境变量：

| 变量 | 用途 |
| --- | --- |
| `SSHELL_STATE` | 覆盖 daemon 状态文件路径 |
| `SSHELL_FILE_KEYRING` | 设为 `1` 启用加密文件密钥环后端（仅无系统密钥环时生效，弱于密钥环） |
| `SSH_AUTH_SOCK` | 覆盖 SSH Agent 地址（Windows 上默认使用命名管道） |
