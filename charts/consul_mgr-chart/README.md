# Consul Manager Helm Chart

Consul Manager 的 Helm Chart，采用 Helmfile 结构，支持多环境与全量环境变量覆盖。

> 认证**复用外部 FlyIAM** 提供的 Casdoor，本 Chart **不部署 Casdoor**。

## 特性

- ✅ **无状态应用**：多副本 + 硬性节点亲和性 + Pod 硬反亲和性 + 可选 HPA
- ✅ **零手工初始化**：业务表由程序启动时自动创建
- ✅ **Helmfile + 本地固定版本 Chart**：源码位于 `templates/consul_mgr`，打包为 `charts/consul_mgr-<version>.tgz`，由 `values/_base.yaml.gotmpl` 的 `chartVersion` 固定版本
- ✅ **SWR 镜像与滚动更新**：应用默认使用华为云 SWR 镜像，`imagePullPolicy: IfNotPresent`，`RollingUpdate`（`maxUnavailable: 0`、`maxSurge: 1`）
- ✅ **全量环境变量覆盖**（`{{ env "VAR" | default "值" }}`）
- ✅ **部署前置条件检查**（hooks）
- ✅ **AppArmor 兼容**：所有 Pod/容器设置 `appArmorProfile.type: Unconfined`，保留 seccomp `RuntimeDefault`
- ✅ **自动清理**：`helmfile destroy` 强制清理 PVC/PV/VolumeAttachment/命名空间；CronJob 场景统一 TTL 清理
- ✅ **外置 PostgreSQL / Redis**（密码集中在 `values/_base.yaml.gotmpl` 或 `existingSecret`）
- ✅ **认证对接 FlyIAM**：仅需 Casdoor 地址与从 FlyIAM 获取的应用凭据
- ✅ **跨命名空间引用 Casdoor**：ExternalName Service 别名 + 跨命名空间 FQDN 两种方式
- ✅ **NetworkPolicy**：精确放行 DNS / Casdoor（跨命名空间）/ 数据库 / Redis

## 前置要求

- Kubernetes 1.24+、Helm 3.x、Helmfile 0.150+
- 外置 PostgreSQL（已创建空库 `consul_mgr`）
- 外置 Redis（可选，不可用时自动降级）
- **目标节点已打上 `consul_mgr=true` 标签**（硬性节点亲和性要求，见[节点亲和性配置](#节点亲和性配置)）
- **已部署 FlyIAM**（提供 Casdoor 认证中心），并记录：
  - Casdoor 内网地址（集群内可达）
  - 从 FlyIAM 获取的组织 / 应用 / ClientID / ClientSecret

## 快速开始

```bash
cd charts/consul_mgr-chart

export CONSUL_MGR_DB_HOST="postgres.default.svc.cluster.local"
export CONSUL_MGR_DB_PORT="5432"
export CONSUL_MGR_DB_NAME="consul_mgr"
export CONSUL_MGR_DB_USER="consul_mgr"
export CONSUL_MGR_DB_PASSWORD="your-db-password"
export CONSUL_MGR_JWT_SECRET="your-jwt-secret-at-least-32-chars"
export CONSUL_MGR_ADMIN_PASSWORD="your-admin-password"

# 认证：默认「外置域名方式」，后端通过域名访问 Casdoor
export CONSUL_MGR_CASDOOR_ENDPOINT="https://casdoor.example.com"
export CONSUL_MGR_CASDOOR_PUBLIC_ENDPOINT="https://casdoor.example.com"
export CONSUL_MGR_CASDOOR_ORGANIZATION="flyiam"
export CONSUL_MGR_CASDOOR_APPLICATION="flyiam"

# Casdoor 凭据：二选一
#   方式一：显式提供
# export CONSUL_MGR_CASDOOR_CLIENT_ID="<从 FlyIAM 获取>"
# export CONSUL_MGR_CASDOOR_CLIENT_SECRET="<从 FlyIAM 获取>"
#   方式二（推荐）：配置 FlyIAM 对接，启动时自动获取（上面两项可留空）
export CONSUL_MGR_FLYIAM_API_ENDPOINT="http://flyiam.flyiam.svc.cluster.local:8081"
export CONSUL_MGR_FLYIAM_SERVICE_TOKEN="<FlyIAM 页面生成的 API 令牌>"

# 为目标节点打标签（硬性节点亲和性要求）
kubectl get nodes
kubectl label nodes <node-1> consul_mgr=true
kubectl label nodes <node-2> consul_mgr=true

helmfile sync
```

> 默认即外置域名方式（`casdoorInCluster=false`），无需配置命名空间。
> 若 Casdoor 仅在集群内可达，见下文「认证接入方式」的集群内方式。

首次启动会自动建表，无需手工执行 SQL。

## Chart 更新与生命周期

```bash
# 重新打包本地 Chart（默认使用 templates/consul_mgr/Chart.yaml 版本）
bash update-charts.sh

# 指定版本并同步更新 values/_base.yaml.gotmpl 中的 chartVersion
bash update-charts.sh --version 1.1.0

# 预览/部署（默认 wait:false，不等待镜像拉取和 Pod Ready）
helmfile -f helmfile.yaml.gotmpl diff
helmfile -f helmfile.yaml.gotmpl sync

# 卸载并自动强制清理 PVC/PV/VolumeAttachment/命名空间
helmfile -f helmfile.yaml.gotmpl destroy
```

> `helmfile sync` 使用本地固定版本 `charts/consul_mgr-<chartVersion>.tgz`，不会自动联网拉取 Chart。
> `prepare` Hook 会自动修正旧 Helm release 遗留资源的归属元数据；`presync` 会自动等待 Terminating 命名空间删除完成；`destroy` cleanup Hook 会强制清理 PVC/PV/VolumeAttachment/命名空间。
> 当前 Chart 不包含 CronJob 和数据库备份脚本；如果后续新增定时任务，请遵循统一规范：CronJob 设置 `ttlSecondsAfterFinished: 3600`，备份脚本使用 `EXIT trap` 确保失败时也清理过期备份。

## 项目结构

```
charts/consul_mgr-chart/
├── helmfile.yaml.gotmpl          # Helmfile 主配置（多环境、hooks、自动清理）
├── update-charts.sh              # 本地 Chart 打包/版本更新脚本
├── values/
│   ├── _base.yaml.gotmpl         # 公共默认值（唯一需要编辑的配置文件）
│   └── consul_mgr.yaml.gotmpl    # Chart 值模板
├── templates/
│   └── consul_mgr/               # 本地 Chart 源码
│       ├── Chart.yaml
│       ├── values.yaml           # helm lint / 独立安装默认值
│       └── templates/
│           ├── deployment.yaml
│           ├── service.yaml
│           ├── secret.yaml
│           ├── serviceaccount.yaml
│           ├── hpa.yaml
│           ├── networkpolicy.yaml
│           ├── casdoor-external-service.yaml
│           └── NOTES.txt
└── charts/
    └── consul_mgr-1.0.0.tgz      # 固定版本打包产物（helmfile 引用）
```

## 多环境

| 环境 | 命名空间 | 副本数 | HPA |
|------|---------|--------|-----|
| default | consul-mgr | 2 | 否 |
| dev | consul-mgr-dev | 1 | 否 |
| staging | consul-mgr-staging | 2 | 否 |
| prod | consul-mgr | 3 | 是（3~10） |

> ⚠️ Pod 反亲和为**硬性打散**（`required`），带 `consul_mgr=true` 标签的节点数需
> **≥ 应用副本数**；启用 HPA 时上限同样受节点数限制
> （`CONSUL_MGR_HPA_MAX_REPLICAS` 过大将出现 Pending）。

## 关键配置

`values/_base.yaml.gotmpl` 集中管理（全部支持环境变量覆盖）：

| 变量 | 说明 | 默认 |
|------|------|------|
| `CONSUL_MGR_NAMESPACE` | 命名空间 | `consul-mgr` |
| `CONSUL_MGR_REPLICAS` | 应用副本数 | `2` |
| `CONSUL_MGR_IMAGE_REGISTRY` | 应用镜像仓库（华为云，国内可访问） | `swr.cn-east-3.myhuaweicloud.com` |
| `CONSUL_MGR_IMAGE_REPOSITORY` | 应用镜像路径 | `iflyelf/consul-mgr` |
| `CONSUL_MGR_IMAGE_TAG` | 应用镜像标签 | `latest` |
| `CONSUL_MGR_CHART_VERSION` | 本地打包 Chart 版本（对应 `charts/consul_mgr-<version>.tgz`） | `1.0.0` |
| `CONSUL_MGR_IMAGE_PULL_POLICY` | 应用镜像拉取策略 | `IfNotPresent` |
| `CONSUL_MGR_NODE_LABEL` / `CONSUL_MGR_NODE_LABEL_VALUE` | 硬性节点亲和性标签 | `consul_mgr` / `true` |
| `CONSUL_MGR_DB_HOST` / `CONSUL_MGR_DB_PASSWORD` | 数据库 | - |
| `CONSUL_MGR_REDIS_HOST` / `CONSUL_MGR_REDIS_PASSWORD` | 缓存 | - |
| `CONSUL_MGR_JWT_SECRET` | JWT 密钥 | - |
| `CONSUL_MGR_ADMIN_PASSWORD` | 管理员密码 | - |
| `CONSUL_MGR_CASDOOR_DEFAULT_PASSWORD` | 新增用户默认密码（生产请覆盖） | `ysyh!9Sky` |
| `CONSUL_MGR_CASDOOR_ENDPOINT` | Casdoor 地址（必填；集群内方式见下） | - |
| `CONSUL_MGR_CASDOOR_PUBLIC_ENDPOINT` | Casdoor 浏览器地址（留空回退 Endpoint） | - |
| `CONSUL_MGR_CASDOOR_IN_CLUSTER` | Casdoor 是否在集群内 | `false` |
| `CONSUL_MGR_CASDOOR_CLIENT_ID` / `..._SECRET` | 应用凭据（可留空，见下方「自动获取」） | - |
| `CONSUL_MGR_CASDOOR_ORGANIZATION` | 组织 | `flyiam` |
| `CONSUL_MGR_CASDOOR_APPLICATION` | 应用 | `flyiam` |
| `CONSUL_MGR_FLYIAM_API_ENDPOINT` | FlyIAM 地址（用于字段同步 + 自动获取 Casdoor 凭据） | - |
| `CONSUL_MGR_FLYIAM_SERVICE_TOKEN` | FlyIAM 服务令牌（API 令牌或 `SERVICE_TOKEN`） | - |

> **自动获取 Casdoor 凭据（推荐）**：配置 `CONSUL_MGR_FLYIAM_API_ENDPOINT` +
> `CONSUL_MGR_FLYIAM_SERVICE_TOKEN` 后，`CASDOOR_CLIENT_ID` / `CASDOOR_CLIENT_SECRET`
> **可留空**——启动时（以及页面保存 FlyIAM 配置后）会自动向 FlyIAM
> `GET /api/casdoor/app-credentials` 获取并落库，**无需手工填写**。
> `CASDOOR_ENDPOINT` 仍须显式提供（非敏感，且 FlyIAM 的地址可能是其命名空间内短名）。

> **页面可配置（推荐）**：安全/跨域、审计、权限、日志、JWT 过期/签发者、
> 管理员用户名/邮箱、Consul 默认、FlyIAM 对接、Casdoor 连接（组织/应用/证书等）
> 均已改为「页面配置」——存于数据库（**DB 优先 / env 兜底**），
> 在「人员组织 → 系统设置」（或「用户字段」页的自动同步配置）中修改，**保存即生效，
> 无需改 Chart 或环境变量**。这些项**已从 Chart 移除**，仅保留下方「引导必需」的配置。
>
> 其中 **Casdoor 连接**（地址 / 组织 / 应用 / 凭据等）修改后会**原子热重载**客户端，
> **无需重启 Pod**；若重建失败（如地址不可达），配置已保存但旧客户端仍继续服务并提示错误。

> **引导必需（Chart 保留）**：`DATABASE_URL`（或 DB 分项）、`REDIS_*`、`JWT_SECRET`、
> `ADMIN_PASSWORD`、`CASDOOR_ENDPOINT` / `CASDOOR_PUBLIC_ENDPOINT` /
> `CASDOOR_CERTIFICATE` / `CASDOOR_ORGANIZATION` / `CASDOOR_APPLICATION` /
> `CASDOOR_DEFAULT_PASSWORD`，以及二选一的凭据来源：
> ① `CASDOOR_CLIENT_ID` / `CASDOOR_CLIENT_SECRET`，或
> ② `CONSUL_MGR_FLYIAM_API_ENDPOINT` + `CONSUL_MGR_FLYIAM_SERVICE_TOKEN`（自动获取）。
> 原因：登录与**首次**启动校验依赖它们，且登录前无法访问设置页（先有鸡还是蛋）。
>
> 启动时先加载数据库中的页面设置、**之后**才校验 Casdoor 连接，因此
> **已有 `app_settings` 记录的实例可去掉上述 `CASDOOR_*` 环境变量**，仅靠数据库启动；
> 其余配置保存于数据库，Pod 重启后仍生效。

> ⚠️ 生产环境请通过环境变量或 `existingSecret` 覆盖 `CONSUL_MGR_DB_PASSWORD`、
> `CONSUL_MGR_JWT_SECRET`、`CONSUL_MGR_ADMIN_PASSWORD`、
> `CONSUL_MGR_CASDOOR_DEFAULT_PASSWORD`（Chart 默认值仅便于快速开始）。

> Chart 仅暴露 ClusterIP Service，不包含 Ingress；域名/HTTPS 请在集群入口层（Ingress Controller / Gateway）统一配置。

## 节点亲和性配置

Consul Manager 配置了**硬性节点亲和性**，必须调度到带 `consul_mgr=true` 标签的
Linux 节点。部署前需为目标节点打标签：

```bash
# 查看节点
kubectl get nodes

# 为节点打标签
kubectl label nodes <node-1> consul_mgr=true
kubectl label nodes <node-2> consul_mgr=true

# 确认标签
kubectl get nodes -l consul_mgr=true
```

渲染后的亲和性规则：

```yaml
affinity:
  nodeAffinity:
    requiredDuringSchedulingIgnoredDuringExecution:
      nodeSelectorTerms:
        - matchExpressions:
            - key: consul_mgr    # nodeLabel
              operator: In
              values:
                - "true"          # nodeLabelValue
            - key: kubernetes.io/os
              operator: In
              values:
                - linux
  podAntiAffinity:            # 硬性打散：多副本不共节点
    requiredDuringSchedulingIgnoredDuringExecution:
      - labelSelector:
          matchExpressions:
            - key: app.kubernetes.io/name
              operator: In
              values:
                - consul_mgr
        topologyKey: kubernetes.io/hostname
```

标签由 `CONSUL_MGR_NODE_LABEL` / `CONSUL_MGR_NODE_LABEL_VALUE` 控制（默认
`consul_mgr` / `true`）：

```bash
export CONSUL_MGR_NODE_LABEL="consul_mgr"
export CONSUL_MGR_NODE_LABEL_VALUE="true"
```

> ⚠️ **硬性调度**：节点数不满足时 Pod 会一直 `Pending`，可用
> `kubectl describe pod -n consul-mgr <pod>` 查看调度事件。
>
> 打散为硬性（`required`），**带 `consul_mgr=true` 标签的节点数需 ≥ 副本数**
> （默认 2，可用 `CONSUL_MGR_REPLICAS` 调整）。

## 安装后验证

```bash
kubectl get pods -n consul-mgr
kubectl logs -n consul-mgr deploy/consul-mgr | grep -E "数据库|Casdoor"
```

预期日志：

```
✅ 数据库连接成功
✅ 数据库初始化完成
✅ Casdoor 客户端初始化成功
```

## 使用 existingSecret（推荐生产环境）

```bash
kubectl create secret generic consul-mgr-secret \
  --from-literal=DB_PASSWORD='...' \
  --from-literal=REDIS_PASSWORD='...' \
  --from-literal=JWT_SECRET='...' \
  --from-literal=ADMIN_PASSWORD='...' \
  --from-literal=CASDOOR_CLIENT_ID='...' \
  --from-literal=CASDOOR_CLIENT_SECRET='...' \
  -n consul-mgr

export CONSUL_MGR_EXISTING_SECRET="consul-mgr-secret"
helmfile sync
```

> Secret 需包含 key：`DB_PASSWORD`、`REDIS_PASSWORD`、`JWT_SECRET`、`ADMIN_PASSWORD`、`CASDOOR_CLIENT_ID`、`CASDOOR_CLIENT_SECRET`。

## 认证接入方式

**默认：外置域名方式（推荐）**

Casdoor 已通过 Ingress / 网关以域名对外暴露，后端直接通过域名访问：

```bash
export CONSUL_MGR_CASDOOR_ENDPOINT="https://casdoor.example.com"
export CONSUL_MGR_CASDOOR_PUBLIC_ENDPOINT="https://casdoor.example.com"
# casdoorInCluster 默认 false
```

> 外置域名默认走标准端口 **443（https）/ 80（http）**，NetworkPolicy 已同时放行两者；
> 如使用非标准端口，请设置 `CONSUL_MGR_NETWORK_POLICY_CASDOOR_PORTS`（如 `8443`）。

**可选：集群内方式（Casdoor 仅集群内可达）**

```bash
export CONSUL_MGR_CASDOOR_IN_CLUSTER="true"
export CONSUL_MGR_CASDOOR_NAMESPACE="flyiam"
# 二选一：
export CONSUL_MGR_CASDOOR_ENDPOINT="http://casdoor.flyiam.svc.cluster.local:8000"   # 方式 A：FQDN
# 或 enable 别名后继续用短名 http://casdoor:8000                                     # 方式 B
export CONSUL_MGR_CASDOOR_EXTERNAL_SERVICE_ENABLED="true"
```

方式 B 会创建 ExternalName Service 别名：

```yaml
kind: Service
metadata:
  name: casdoor                    # 别名（位于 consul-mgr 命名空间）
spec:
  type: ExternalName
  externalName: casdoor.flyiam.svc.cluster.local
```

相关变量：

| 变量 | 说明 | 默认 |
|------|------|------|
| `CONSUL_MGR_CASDOOR_IN_CLUSTER` | Casdoor 是否在集群内 | `false` |
| `CONSUL_MGR_CASDOOR_NAMESPACE` | FlyIAM 所在命名空间（集群内方式） | `flyiam` |
| `CONSUL_MGR_CASDOOR_SERVICE_NAME` | FlyIAM 中 Casdoor Service 名 | `casdoor` |
| `CONSUL_MGR_CASDOOR_SERVICE_PORT` | Casdoor 端口（集群内方式） | `8000` |
| `CONSUL_MGR_CASDOOR_EXTERNAL_SERVICE_ENABLED` | 是否创建别名 | `false` |
| `CONSUL_MGR_CASDOOR_EXTERNAL_SERVICE_NAME` | 别名名称 | `casdoor` |

## NetworkPolicy 网络策略

Chart 默认创建 NetworkPolicy（`CONSUL_MGR_NETWORK_POLICY_ENABLED=true`），
仅放行必要流量（需 CNI 支持，如 Calico / Cilium / Antrea）：

- **入站**：应用端口（默认放开所有来源，可用 `allowAllIngress=false` 收紧到指定命名空间）
- **出站**：
  - DNS（kube-system:53）
  - **Casdoor**：
    - 外置域名方式（默认）：放行标准端口 443/80 到任意目标；填 `networkPolicyCasdoorCidrs` 后仅放行对应网段
    - 集群内方式：`namespaceSelector=flyiam` + `podSelector=component=casdoor`
  - **Consul 集群**：地址/端口运行时可配，`consulCidrs` 为空时不限制（`- {}`）
  - 数据库（PostgreSQL 端口，可选按 `dbCidrs` 收紧）
  - Redis（启用缓存时）

| 变量 | 说明 | 默认 |
|------|------|------|
| `CONSUL_MGR_NETWORK_POLICY_ENABLED` | 是否创建 NetworkPolicy | `true` |
| `CONSUL_MGR_NETWORK_POLICY_ALLOW_ALL_INGRESS` | 入站放开所有来源 | `true` |
| `CONSUL_MGR_NETWORK_POLICY_INGRESS_NAMESPACES` | 收紧入站时允许的命名空间（逗号分隔） | 空 |
| `CONSUL_MGR_NETWORK_POLICY_CASDOOR_CIDRS` | 外置 Casdoor 域名对应网段（逗号分隔） | 空 |
| `CONSUL_MGR_NETWORK_POLICY_CASDOOR_PORTS` | 外置 Casdoor 端口（逗号分隔） | `443,80` |
| `CONSUL_MGR_NETWORK_POLICY_CONSUL_CIDRS` | Consul 集群网段（逗号分隔，全端口） | 空 |
| `CONSUL_MGR_NETWORK_POLICY_DB_CIDRS` | 数据库/Redis 目标网段（逗号分隔） | 空 |
| `CONSUL_MGR_NETWORK_POLICY_ALLOW_ALL_EGRESS` | 放行全部出站（调试） | `false` |
| `CONSUL_MGR_CASDOOR_POD_LABEL_KEY` / `_VALUE` | Casdoor Pod 标签（集群内方式） | `app.kubernetes.io/component` / `casdoor` |

> ⚠️ Consul 集群地址/端口在运行时按「服务组」配置，无法预先穷举。
> `CONSUL_MGR_NETWORK_POLICY_CONSUL_CIDRS` 为空时出站对 Consul 不限制；
> 填写后可真正收紧出站。

> 收紧示例（入站仅入口控制器命名空间，出站限定 Casdoor / Consul / DB 网段）：
>
> ```bash
> export CONSUL_MGR_NETWORK_POLICY_ALLOW_ALL_INGRESS=false
> export CONSUL_MGR_NETWORK_POLICY_INGRESS_NAMESPACES="ingress-nginx"
> export CONSUL_MGR_NETWORK_POLICY_CASDOOR_CIDRS="203.0.113.0/24"
> export CONSUL_MGR_NETWORK_POLICY_CASDOOR_PORTS="443"
> export CONSUL_MGR_NETWORK_POLICY_CONSUL_CIDRS="10.0.56.0/24,10.1.0.0/16"
> export CONSUL_MGR_NETWORK_POLICY_DB_CIDRS="10.0.51.0/24,10.1.230.0/24"
> ```

## 对接 FlyIAM 的注意事项

1. 默认外置域名方式：`CONSUL_MGR_CASDOOR_ENDPOINT` 应为集群可访问的域名（通常 HTTPS）。
2. `CONSUL_MGR_CASDOOR_PUBLIC_ENDPOINT` 必须是**浏览器可达**地址，否则登录跳转会失败。
3. 需在 FlyIAM/Casdoor 应用中把回调地址加入白名单：`http(s)://<你的域名>/callback`。
4. 组织与应用默认 `flyiam` / `flyiam`，与 FlyIAM 配置保持一致。
5. 集群内方式（`CONSUL_MGR_CASDOOR_IN_CLUSTER=true`）下若启用 NetworkPolicy，
   需确保 FlyIAM 的 Casdoor Pod 带有 `app.kubernetes.io/component=casdoor`
   标签（FlyIAM Chart 默认已带）。

## 运维操作

统一在 `charts/consul_mgr-chart` 目录执行：

```bash
# 安装部署
helmfile -f helmfile.yaml.gotmpl sync

# 更新（修改配置/镜像后重新同步）
helmfile -f helmfile.yaml.gotmpl diff     # 查看变更
helmfile -f helmfile.yaml.gotmpl sync     # 应用变更

# 指定环境
helmfile -f helmfile.yaml.gotmpl -e prod sync

# 卸载
helmfile -f helmfile.yaml.gotmpl destroy
```

## 故障排查

| 现象 | 处理 |
|------|------|
| Pod Pending（节点亲和性不满足） | `kubectl get nodes -l consul_mgr=true` 确认节点已打标签，或调整 `CONSUL_MGR_NODE_LABEL` |
| Pod CrashLoopBackOff | `kubectl logs` 查看；确认数据库可达、`JWT_SECRET` 与 `ADMIN_PASSWORD` 已设置 |
| 启动报 Casdoor 客户端初始化失败 | 检查 `CONSUL_MGR_CASDOOR_CLIENT_ID/SECRET` 是否从 FlyIAM 正确获取 |
| 登录报 Redirect URI 错误 | 在 FlyIAM/Casdoor 应用白名单中加入回调地址 |
| 浏览器跳转 localhost | 设置 `CONSUL_MGR_CASDOOR_PUBLIC_ENDPOINT` 为浏览器可达地址 |

## 更多文档

- [Kubernetes 部署](../../docs/deployment/kubernetes.md)
- [FlyIAM 认证对接](../../docs/deployment/flyiam.md)
- [架构设计](../../docs/design/architecture.md)
