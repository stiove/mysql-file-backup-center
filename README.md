# MySQL 与文件备份中心

在 Win10 运行 Docker Compose。Vue 后台保存公网服务器、业务数据库和指定文件目录。Go 服务主动通过 SSH 访问公网机。MySQL 在内网持续复制，文件经过 SFTP 拉取到 Windows 目录。

## Win10 启动

在支持 Docker Desktop 和 WSL 2 的 Win10 上启用 Linux 容器。16 GB 内存的机器可先给 Docker 使用约 9 GB 内存。MySQL 数据盘为 Docker 命名卷，需在 Docker Desktop 中查看其磁盘映像实际所在盘。文件归档保存在下面设置的 Windows 目录。

下载仓库并解压，进入包含 `compose.yaml` 的目录，在 PowerShell 运行。

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\setup.ps1 -BackupDir D:/Backup
docker compose up -d --build
docker compose ps
```

在 Win10 打开 [备份中心](http://127.0.0.1:8080)。后台用户名和密码来自本机 `.env` 的 `ADMIN_USER` 和 `ADMIN_PASSWORD`，查看从库用 `READER_PASSWORD`。首次生成后保管 `.env`，其中 `BACKUP_KEY` 用来解密配置库保存的源服务器凭据。需从另一台内网电脑访问时，可通过现有带 HTTPS 和认证的内网入口转发后台，查询端口默认绑定在本机。

## 公网源服务器

- CentOS 或 Ubuntu 的 SSH 账号需要 SFTP 访问指定文件目录，并允许 TCP 转发到源 MySQL 地址。MySQL 装在本机时建议填写 `127.0.0.1:3306`。通过已信任的服务器会话执行 `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`，将服务端实际协商的主机公钥 SHA256 指纹填入后台。
- 支持 MySQL 8.0 和 8.4。源库需要开启 binlog、使用 ROW 格式、配置非零 server_id，且实例 binlog 覆盖所选数据库。日志保留时间需要覆盖全量阶段及预期最长断线时间。所选库的表使用 InnoDB，首次全量期间避开 DDL 变更。
- 用专用 MySQL 账号进行复制和一致性导出。账号主机部分按 SSH 转发到 MySQL 后的实际连接来源配置。以下为 SSH 和 MySQL 在同一主机、连接来源匹配 `127.0.0.1` 的授权示例。对每个所选库执行对应的库级授权。

```sql
-- 将用户名、密码和数据库名替换为实际配置。
CREATE USER 'backup_center'@'127.0.0.1' IDENTIFIED BY 'REPLACE_WITH_STRONG_PASSWORD';
GRANT REPLICATION SLAVE, REPLICATION CLIENT, RELOAD, SHOW_ROUTINE ON *.* TO 'backup_center'@'127.0.0.1';
GRANT SELECT, SHOW VIEW, TRIGGER, EVENT ON `business_db`.* TO 'backup_center'@'127.0.0.1';
```

## 首次全量和后续运行

1. 在「服务器」添加公网机并测试连接。
2. 在「数据库」选库并保存「下一个北京时间 00:00」。后台会显示实际计划时间。若部署时已过预定的零点，可从同一页面立即初始化。
3. 在「文件归档」添加目录并选限速或夜间策略。新目录默认从下一个北京时间 00:00 开始第一次扫描。
4. 保持 Win10 唤醒和 Docker Desktop 运行。首次任务在到点后由 Go 服务领取。数据库从库追平后提供连接信息，文件完成后可以在后台查到归档路径。
5. 磁盘空间显示来自文件归档目录的挂载。手工清理归档文件后，后台仍可查到索引，文件状态显示为已清理。

### 数据库

四个服务器槽位各有两个 MySQL 8.4 实例。首次初始化从源库导出一致性快照，读出对应的 binlog 位置并持续接收和执行变更。更换选库集合时，系统在备用实例重新初始化所选数据库，追上后发布新端口，旧端口对应的副本保留到该实例下次被重用。客户端通过页面显示的地址、端口和只读账号 `backup_reader` 查询。

观察复制的接收线程、执行线程和日志位置。超过 60 秒或断开时后台提示异常。遇到 binlog 已清理造成的断档时，检查源端后在后台重新初始化。网络或主库故障的一分钟数据损失目标取决于已传回并持久化的复制位置。源端变更与删除会同步执行。源库的 DDL 和数据库对象变更建议在对应数据库下运行，避免 MySQL 库过滤对跨库语句的解释与预期不一致。例行批量变更前先在测试库核对。

为选定的业务数据库提供复制过滤。原生 MySQL 接收线程会先接收源实例的 binlog，然后按库过滤执行。源实例中其他库的变更可能出现在内网 relay log 中。从库导出的存储过程、视图、触发器等对象保留原定义，查询依赖对应 DEFINER 权限的对象时应由 DBA 核对权限和所需依赖。

### 文件

每个目录第一次扫描会拉取已有文件，之后只收未归档的相对路径。同一路径被覆盖、在源端删除或在 Win10 手工清理后，都不会重拉。使用唯一文件名的上传目录、图片、附件和归档包适用这项规则。

- **全天限速**按配置周期检查目录。同一台公网机一次处理一个目录。
- **夜间不限速**在北京时间 00:00–04:00 运行，到 04:00 保留断点，下一夜继续。
- 已检测到该服务器数据库复制积压时，文件拉取暂停，给持续复制让出带宽。
- 源端符号链接跳过。Windows 路径冲突会标出失败，已归档的文件保留。文件从暂存发布到正式路径时依赖挂载盘支持不覆盖重命名或硬链接。
- 文件路径位于 `D:/Backup/server-<服务器编号>/files-<目录编号>/`，后台搜索结果显示完整路径。

## 更新和故障查看

```powershell
docker compose up -d --build
docker compose logs --tail 100 backup
docker compose logs --tail 100 replica-1-a
```

应用配置和从库分别保存在 Docker 命名卷中。更新时使用相同目录和 Compose 项目名，以便容器重新挂载对应数据卷。操作 Docker 数据卷时，请先确认目标卷名称和当前使用的从库端口。

本地开发依赖 Go 1.25、Node.js 24 和 MySQL 客户端。Vue 构建命令为 `npm ci && npm run build`，在 `web` 下运行。Go 代码可用 `go test ./...` 和 `go vet ./...` 检查。Dockerfile 在构建阶段会验证两个版本的 MySQL 客户端是否可执行。
