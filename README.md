# terraform-provider-homelab

Homelab 平台自有 API 的 Terraform provider。后端默认以调用方的 **SPIFFE 身份**认证：每次请求从本地
Workload API 取对应 audience 的 JWT-SVID，provider 不保存任何凭据；Ayatori 另可用 `AYATORI_TOKEN` 或 ayatori CLI
的登录（见 [Ayatori](#ayatori)）。资源按领域命名（`homelab_<domain>_…`），新后端以 provider 配置中独立的块接入。

没有 Workload API socket 的环境（GitHub Actions 经 spire-identity-exchange 取 SVID）可以设
`HOMELAB_JWT_SVID_IAM_LOGIN`：设置时直接用这个 JWT-SVID（aud `iam-login`）调用 iam-login，优先于
`spiffe_endpoint_socket`。调用方负责在 SVID 有效期内完成这次运行。数据源 `homelab_oidc_subject` 换 token 用的 SVID
（aud 为 iam-login 的 issuer）同理由 `HOMELAB_JWT_SVID_IAM_LOGIN_ISSUER` 提供。

| 资源 | 后端 | 说明 |
|---|---|---|
| `homelab_oidc_client` | iam-login（`sso.ddupan.top`） | 授权码 OIDC 客户端（confidential 或 public）；secret 只在创建/轮换时可得 |
| `homelab_machine_client` | iam-login（`sso.ddupan.top`） | 机器客户端：以 SPIFFE JWT-SVID 认证换 `client_credentials` token，没有 secret |
| `homelab_oidc_subject`（数据源） | iam-login（`sso.ddupan.top`） | 按 AD 用户名查 iam-login 为该账号签发的 OIDC `sub`，用于 Ayatori 角色绑定 |
| `homelab_ayatori_project` | Ayatori 原生控制面 | 项目：授权边界与资源的命名空间；只有平台 admin 创建与删除 |
| `homelab_ayatori_project_role_binding`、`homelab_ayatori_platform_role_binding` | Ayatori 原生控制面 | 角色绑定：不可修改，改动即替换；创建等到生效（Active） |
| `homelab_ayatori_loadbalancer_backend` | Ayatori 原生控制面 | 一组后端成员与健康检查，同项目的多个 LoadBalancer 端口可共用 |
| `homelab_ayatori_loadbalancer` | Ayatori 原生控制面 | L4 TCP 入口：地址池中的 VIP 与转发到 backend 的端口 |

## 用法

```hcl
terraform {
  required_providers {
    homelab = { source = "terraform.lab.ddupan.top/ddupan/homelab" }
  }
}

provider "homelab" {
  iam_login = { endpoint = "https://sso.ddupan.top" }
  # spiffe_endpoint_socket 默认取 SPIFFE_ENDPOINT_SOCKET
}

resource "homelab_oidc_client" "gitea" {
  id            = "gitea"
  name          = "Gitea"
  redirect_uris = ["https://git.ddupan.top/user/oauth2/sso/callback"]
  scopes        = ["openid", "profile", "email", "groups"]
  pkce_required = false # Gitea 1.27 不发 PKCE
}
```

- 调用方的 SPIFFE ID 须在 iam-login 的 `iam.clients.spiffe.admin-ids` 中，JWT-SVID audience 为 `iam-login`。
- `secret` 为 sensitive，会进入 state；把它写入 OpenBao（如 `vault_kv_secret_v2`）供应用读取。state 本身按敏感数据保管。
- 改 `secret_rotation` 的值即轮换 secret，旧值立即失效。
- public 客户端（CLI、浏览器应用，如 Incus）：`public_client = true`，没有 secret（`secret` 为 null），必须保持
  `pkce_required = true`；创建后不能改类型（改动即替换）。`device_authorization = true` 另外开启 device 授权
  （RFC 8628）；`audiences` 给自己校验 `aud` 的资源加上额外 audience。需要 iam-login 支持这三个字段的版本。

  ```hcl
  resource "homelab_oidc_client" "incus" {
    id                   = "incus"
    name                 = "Incus"
    redirect_uris        = ["https://incus.lab.ddupan.top/oidc/callback"]
    scopes               = ["openid", "offline_access"]
    public_client        = true
    device_authorization = true
    audiences            = ["https://incus.lab.ddupan.top"]
  }
  ```
- `token_endpoint_auth_method`（RFC 7591）：confidential 客户端出示 secret 的方式，缺省 `client_secret_basic`。
  只给发不了 Basic 的应用设 `client_secret_post`（如 Artifact Keeper）；public 客户端固定 `none`。从配置里删掉
  不会改回，要改回就显式写 `client_secret_basic`。需要支持该字段的 iam-login 版本。
- 导入：`terraform import homelab_oidc_client.gitea gitea`。已有 secret 无法读回，导入后设置 `secret_rotation` 取得新 secret。

## 机器客户端

工作负载以自己的 JWT-SVID（audience 为 iam-login 的 issuer，如 `https://sso.ddupan.top`）在 token 端点认证，
`client_id` 填资源的 `id`，换取 iam-login 签发的 access token，再交给按 `iss` + `aud` 认 token 的下游。

```hcl
resource "homelab_machine_client" "ci_publisher" {
  id        = "ci-publisher"
  name      = "CI 发布"
  spiffe_id = "spiffe://ddupan.top/ci/*" # 以 /* 结尾：该路径下的所有工作负载（按整段匹配）
  scopes    = ["artifacts.write"]
  audiences = ["artifact-keeper"]        # 下游校验的 aud
}
```

- `enabled = false` 立即停止签发。
- `permissions`：iam-login 自己的权限（如 `iam.users.read`，见[按用户名查 OIDC sub](#按用户名查-oidc-sub)），与 `scopes`
  分开填；iam-login 拒绝在 `scopes` 里写 `iam.` 开头的值。需要支持 permissions 的 iam-login 版本。
- 需要支持 `/api/iam/machine-clients` 的 iam-login 版本。
- 导入：`terraform import homelab_machine_client.ci_publisher ci-publisher`。

## 按用户名查 OIDC sub

Ayatori 角色绑定以 `user:<sub>` 指定用户。`sub` 不会变也不会被重用，用户名会，所以绑定里写 `sub`，由数据源从
AD 用户名查出 iam-login 签发的 `sub`：

```hcl
provider "homelab" {
  iam_login = { endpoint = "https://sso.ddupan.top", client_id = "terraform" }
  ayatori   = { endpoint = "https://ayatori.lab.ddupan.top" }
}

data "homelab_oidc_subject" "carol" { username = "carol.w" }

resource "homelab_ayatori_project_role_binding" "carol" {
  project = "web"
  role    = "view"
  subject = "user:${data.homelab_oidc_subject.carol.sub}"
}
```

- 查询不用管理员的 SVID 直接调，而是先以 JWT-SVID（aud 为 iam-login 的 issuer，从其 discovery 读取）向 token 端点
  认证，走 `client_credentials` 申请 `iam.users.read`，再带这个 token 查询。token 在过期前复用。
- 因此要先在 iam-login 登记一个机器客户端：`spiffe_id` 覆盖调用方，`permissions` 含 `iam.users.read`，
  `audiences` 含 `iam-login`。`client_id` 填它的 ID；不填时用以调用方 SPIFFE ID 为 ID 登记的那个客户端。

  ```hcl
  resource "homelab_machine_client" "terraform" {
    id          = "terraform"
    name        = "Terraform"
    spiffe_id   = "spiffe://ddupan.top/ci/terraform"
    permissions = ["iam.users.read"]
    audiences   = ["iam-login"]
  }
  ```
- 查不到账号，或多个目录里各有一个同名账号，都报错，不猜。
- 需要提供 `GET /api/iam/users` 的 iam-login 版本（iam-login#72）。

## Ayatori

控制面的选择学 kubernetes provider：写 `endpoint`，或显式写 `config_path` 使用 ayatori CLI 保存的环境与登录，
二者互斥；provider 不会隐式读取 `~/.ayatori`。

```hcl
provider "homelab" {
  # CI 与节点：clientID 与 issuer 取自 endpoint 的发现信息（GET /v1/discovery）。
  # token 取 AYATORI_TOKEN（如 CI 换来的 JWT-SVID），否则从 SPIFFE Workload API 取 JWT-SVID。
  ayatori = {
    endpoint = "https://ayatori.lab.ddupan.top"
    ca_file  = "/etc/ayatori/ca.crt" # 服务端证书不由系统根证书签发时必填
  }
}

provider "homelab" {
  # 本机由人执行（先 `ayatori login`）：环境、CA 与登录都来自 CLI 的配置目录。
  ayatori = {
    config_path    = "~/.ayatori"
    config_context = "prod" # 省略时为 CLI 的当前环境
  }
}

resource "homelab_ayatori_project" "web" { name = "web" }

resource "homelab_ayatori_project_role_binding" "deploy" {
  project = homelab_ayatori_project.web.name
  role    = "edit"
  subject = "spiffe://ddupan.top/ci/github/ddupan/web/deploy"
}

resource "homelab_ayatori_loadbalancer_backend" "pg" {
  project      = homelab_ayatori_project.web.name
  name         = "pg"
  endpoints    = [{ address = "10.0.0.5", port = 5432 }]
  health_check = { type = "TCP" }
}

resource "homelab_ayatori_loadbalancer" "pg" {
  project = homelab_ayatori_project.web.name
  name    = "pg"
  ports   = [{ port = 5432, backend = homelab_ayatori_loadbalancer_backend.pg.name }]
}
```

- 没有 `ca_file` 时只信任系统根证书：服务端在发现信息里声明了自己的 CA 时报错，提示设置 `ca_file`（不首次信任）。
- 授权是最终一致的：角色绑定创建后等到 `state = "Active"` 才算创建完成（`timeouts = { create = "5m" }`），
  同一次 apply 中依赖该权限的资源不会得到 403。`subject` 写 `user:<OIDC sub>`、`group:<组名>` 或 SPIFFE ID。
- 更新带 If-Match：plan 之后对象被别人改过时 apply 失败并提示重新 plan，不覆盖对方的改动。
- `address` 省略时自动分配并保持；写上不同的地址即替换 LoadBalancer。`hostname` 在 DNS 发布后才出现。
  删除等到对象消失（DNS 记录删除、VIP 释放，`timeouts = { delete = "10m" }`），之后可以删除项目或复用地址。
  创建只等 VIP 分配，不等 LB 主机生效。
- 省略的参数取 API 的默认值（如 `drain_timeout = "30s"`、`idle_timeout = "1h"`）；从配置里删掉即回到默认值。
  时长按含义比较（`90m` 与 `1h30m` 相同）。
- 导入：`homelab_ayatori_project` 用名称，`homelab_ayatori_loadbalancer_backend`、`homelab_ayatori_loadbalancer`
  用 `<project>/<name>`，项目角色绑定用 `<project>/<绑定 ID>`，平台角色绑定用绑定 ID。

## 开发

```sh
go test ./...
go build -o terraform-provider-homelab
```

Ayatori 的验收测试在测试进程中运行真实控制面（`go.ddupan.top/ayatori/controlplanetest`），需要 terraform 与一个可以
建库的 PostgreSQL：

```sh
TF_ACC=1 AYATORI_TEST_POSTGRES='postgres://postgres:<password>@127.0.0.1:5432/postgres?sslmode=disable' \
  go test ./internal/provider -run '^TestAcc'
```

本地试用可在 `~/.terraformrc` 用 `dev_overrides` 指向构建产物。

## 发布

发布分两半，签名只在维护者本机完成：

1. 打 `vX.Y.Z` tag：release.yml 的 `build` job（GitHub 托管 runner）测试后执行 `scripts/build-release`，构建
   linux/amd64、linux/arm64 的 zip 与 `SHA256SUMS`；`release` job（homelab ARC runner，`runs-on: homelab`）
   以 `spiffe://ddupan.top/ci/github/ddupan/terraform-provider-homelab/release` 登录 OpenBao，执行
   `scripts/release` 上传到静态 registry 的 bucket（homelab-infra `apps/seaweedfs` 的 `terraform-registry`）。
   此时 terraform 还找不到这个版本。已发布的版本拒绝再次上传（重建的 zip 哈希不同，会让已签名的版本失效）。
2. 本机执行 `scripts/publish X.Y.Z`：下载 zip 与 `SHA256SUMS` 并逐一校验，用维护者 YubiKey 上的签名子钥
   `8A887573EFE9762D`（主钥 `0166F47B5400ECC2`）签名（按提示触摸），再写签名、各平台 download 文档，最后更新
   versions 索引。上传凭据经本机 SPIFFE 开发身份从 OpenBao 读取。

签名子钥 **2027-04-07 到期**。延期后对每个已发布版本重新执行 `scripts/publish <version>`，刷新文档里嵌入的公钥。
