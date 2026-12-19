# terraform-provider-homelab

Homelab 平台自有 API 的 Terraform provider。所有后端都以调用方的 **SPIFFE 身份**认证：每次请求从本地
Workload API 取对应 audience 的 JWT-SVID，provider 不保存任何凭据。资源按领域命名（`homelab_<domain>_…`），
新后端以 provider 配置中独立的块接入。

没有 Workload API socket 的环境（GitHub Actions 经 spire-identity-exchange 取 SVID）可以设
`HOMELAB_JWT_SVID_IAM_LOGIN`：设置时直接用这个 JWT-SVID（aud `iam-login`）调用 iam-login，优先于
`spiffe_endpoint_socket`。调用方负责在 SVID 有效期内完成这次运行。数据源 `homelab_oidc_subject` 换 token 用的 SVID
（aud 为 iam-login 的 issuer）同理由 `HOMELAB_JWT_SVID_IAM_LOGIN_ISSUER` 提供。

| 资源 | 后端 | 说明 |
|---|---|---|
| `homelab_oidc_client` | iam-login（`sso.ddupan.top`） | 授权码 OIDC 客户端（confidential 或 public）；secret 只在创建/轮换时可得 |
| `homelab_machine_client` | iam-login（`sso.ddupan.top`） | 机器客户端：以 SPIFFE JWT-SVID 认证换 `client_credentials` token，没有 secret |
| `homelab_metadata_document_client` | iam-login（`sso.ddupan.top`） | 允许的 Client ID Metadata Document（MCP 客户端等）与它可得的 scope |
| `homelab_oidc_subject`（数据源） | iam-login（`sso.ddupan.top`） | 按 AD 用户名查 iam-login 为该账号签发的 OIDC `sub`，用于 Ayatori 角色绑定 |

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
- `permissions`：iam-login 自己的权限（如 `iam.users.read`），与 `scopes` 分开填，用户照常同意；iam-login 拒绝
  在 `scopes` 里写 `iam.` 开头的值。需要支持 permissions 的 iam-login 版本。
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

## Client ID Metadata Document 客户端

以 URL 为 `client_id`、元数据由该 URL 上的文档提供的公开客户端（MCP 客户端等）。iam-login 只抓取登记且启用的
URL，其余都是未知客户端。

```hcl
resource "homelab_metadata_document_client" "claude_code" {
  url    = "https://claude.ai/oauth/claude-code-client-metadata"
  scopes = ["openid", "profile", "email", "groups", "offline_access"]
}
```

- 客户端得到的 scope = `scopes` 与 `permissions`，再与文档 `scope` 参数求交。改小或 `enabled = false` 在下一次请求
  即生效；已签发的 token 不受影响。
- `url` 必须与客户端发送的 `client_id` 完全一致；改动即替换。删除时 iam-login 一并删除抓到的文档、授权记录与 consent。
- 从 iam-login 已废弃的配置 `iam.authorization-server.client-id-metadata-documents` 迁移：该配置里的 URL 在启动时已
  自动登记（scope 为上例的默认值），先 `terraform import homelab_metadata_document_client.claude_code <url>` 接管，
  再删掉配置。
- 需要支持 `/api/iam/metadata-document-clients` 的 iam-login 版本（iam-login#79）。

## 按用户名查 OIDC sub

Ayatori 等以 OIDC `sub` 指定用户（角色绑定的 subject 为 `user:<sub>`）。`sub` 不会变也不会被重用，用户名会，
所以配置里写 AD 用户名，由数据源查出 iam-login 签发的 `sub`：

```hcl
provider "homelab" {
  iam_login = { endpoint = "https://sso.ddupan.top", client_id = "terraform" }
}

data "homelab_oidc_subject" "carol" { username = "carol.w" }

# 例如 Ayatori 角色绑定的 subject："user:${data.homelab_oidc_subject.carol.sub}"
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

## 开发

```sh
go test ./...
go build -o terraform-provider-homelab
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
