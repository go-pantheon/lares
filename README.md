<div align="center">
  <h1>🔐 Lares Game Account Authentication Service</h1>
  <p><em>Specialized game account authentication service with dual-token architecture and multi-platform login support</em></p>
</div>

<p align="center">
<a href="https://github.com/go-pantheon/lares/actions"><img src="https://github.com/go-pantheon/lares/workflows/Go/badge.svg" alt="Build Status"></a>
<a href="https://github.com/go-pantheon/lares/releases"><img src="https://img.shields.io/github/v/release/go-pantheon/lares" alt="Latest Release"></a>
<a href="https://github.com/go-kratos/kratos"><img src="https://img.shields.io/badge/Kratos-v3.0.0-blue" alt="Kratos"></a>
<a href="https://pkg.go.dev/github.com/go-pantheon/lares"><img src="https://pkg.go.dev/badge/github.com/go-pantheon/lares" alt="GoDoc"></a>
<a href="https://goreportcard.com/report/github.com/go-pantheon/lares"><img src="https://goreportcard.com/badge/github.com/go-pantheon/lares" alt="Go Report Card"></a>
<a href="https://github.com/go-pantheon/lares/blob/main/LICENSE"><img src="https://img.shields.io/github/license/go-pantheon/lares" alt="License"></a>
<a href="https://deepwiki.com/go-pantheon/lares"><img src="https://deepwiki.com/badge.svg" alt="Ask DeepWiki"></a>
</p>

<p align="center">
  <a href="README.md">English</a> | <a href="README-zh.md">中文</a>
</p>

## About Lares

**Lares** is a specialized game account authentication service that provides secure, high-performance identity verification for modern gaming applications. Featuring a dual-token architecture (Session + AuthToken), native support for Apple/Google/Facebook login, and game-optimized features like color-based character selection and server routing, Lares transforms complex authentication challenges into simple solutions that game developers can implement quickly while maintaining enterprise-grade security and performance at scale.

## About the go-pantheon Ecosystem

**go-pantheon** is an out-of-the-box game server framework that provides high-performance, highly available game server cluster solutions based on microservice architecture. Lares serves as the authentication hub, collaborating with other core services to form a complete game service ecosystem:

- **Roma**: Game core business service, responsible for game logic processing and data management
- **Janus**: Gateway service, responsible for client connection handling and request forwarding
- **Lares**: Account authentication service, responsible for user authentication and account management
- **Senate**: Backend management service, providing operational management interfaces

## Core Advantages

### 🔒 Secure & Reliable
- **Enterprise-grade Encryption**: Multi-layer encryption protection to prevent account theft
- **Replay Attack Prevention**: Ensures uniqueness and security of each request
- **Third-party Platform Verification**: Supports secure integration with mainstream social platforms

### 🌐 Multi-platform Login
- **Traditional Account**: Username/password registration and login
- **Apple Login**: Supports both Web and App platforms
- **Google Login**: Standard OAuth2 flow
- **Facebook Login**: Quick social account integration

### ⚡ High-performance Architecture
- **Microservice Design**: Supports horizontal scaling and distributed deployment
- **Dual Protocol Support**: Provides both gRPC and HTTP interfaces
- **Fast Token Generation**: Efficient token generation and verification mechanisms

### 🎮 Seamless Game Ecosystem Integration
- **Independent Verification**: Janus gateway can verify tokens independently for faster response
- **Operational Support**: Built-in announcement system supporting game operations
- **Flexible Extension**: Modular design, easy to add new features

## System Architecture

### System Architecture Overview

**Component Relationship Diagram:**

```mermaid
graph TB
    Client["🎮 Game Client"]
    Lares["🔐 Lares<br/>(Authentication Service)"]
    Janus["🔰 Janus<br/>(Gateway Service)"]
    Senate["📊 Senate<br/>(Management Service)"]

    subgraph Roma["⚙️ Roma Game Service Cluster"]
        direction LR
        Player["👤 Player Service"]
        Room["🏠 Room Service"]
        Team["🤝 Team Service"]
        Other["... Other Services"]
    end

    subgraph ThirdParty["🌐 Third-party Platforms"]
        direction LR
        Apple["Apple"]
        Google["Google"]
        Facebook["Facebook"]
    end

    subgraph OwnAccount["🔐 Native Account System"]
        direction LR
        Register["📝 Register/Login"]
        Session["🎫 Session Management"]
        Renewal["🔄 Session Renewal"]
    end

    Client -->|"1.Authentication Request"| Lares
    ThirdParty -->|"Token Verification"| Lares
    OwnAccount -->|"Username/Password & Session Verification"| Lares
    Lares -->|"Return Account Token + Session"| Client
    Client -->|"2.Game Connection + Token"| Janus
    Janus -->|"3.gRPC Call"| Player
    Janus -->|"gRPC Call"| Room
    Janus -->|"gRPC Call"| Team
    Player -->|"Business Response"| Janus
    Room -->|"Business Response"| Janus
    Team -->|"Business Response"| Janus
    Janus -->|"4.Game Data"| Client
    Lares -.->|"User Data"| Senate

    classDef clientStyle fill:#e1f5fe,stroke:#01579b,stroke-width:2px
    classDef laresStyle fill:#fff3e0,stroke:#f57c00,stroke-width:3px
    classDef serviceStyle fill:#f3e5f5,stroke:#4a148c,stroke-width:2px
    classDef gatewayStyle fill:#e8f5e8,stroke:#1b5e20,stroke-width:2px
    classDef thirdPartyStyle fill:#fce4ec,stroke:#c2185b,stroke-width:2px
    classDef ownAccountStyle fill:#e8f5e8,stroke:#2e7d32,stroke-width:2px

    class Client clientStyle
    class Lares laresStyle
    class Janus gatewayStyle
    class Senate serviceStyle
    class Player,Room,Team,Other serviceStyle
    class Apple,Google,Facebook thirdPartyStyle
    class Register,Session,Renewal ownAccountStyle
```

### Lares Internal Architecture

**Lares Service Architecture Diagram:**

```mermaid
graph TB
    subgraph Lares["🔐 Lares Account Authentication Service"]
        direction TB

        subgraph Services["Microservice Modules"]
            direction LR

            subgraph Account["👤 Account Service"]
                AccountAPI["API Layer"]
                AccountBiz["Business Layer"]
                AccountData["Data Layer"]
            end

            subgraph Notice["📢 Notice Service"]
                NoticeAPI["API Layer"]
                NoticeBiz["Business Layer"]
                NoticeData["Data Layer"]
            end

            subgraph Future["🔮 Future Services"]
                ServerAPI["Server Management API"]
                ServerBiz["Server Management Business"]
                ServerData["Server Management Data"]
            end
        end

        subgraph Security["🛡️ Security Components"]
            direction LR
            JWT["JWT Validator"]
            AES["AES Encryptor"]
            Password["Password Hasher"]
            Session["Session Manager"]
        end

        subgraph Platform["🌐 Platform Integration"]
            direction LR
            AppleDomain["Apple Verification"]
            GoogleDomain["Google Verification"]
            FacebookDomain["Facebook Verification"]
        end
    end

    subgraph Infrastructure["Infrastructure"]
        direction LR
        PostgreSQL["PostgreSQL<br/>User Data Storage"]
        Etcd["etcd<br/>Service Discovery"]
    end

    subgraph External["External Services"]
        direction LR
        AppleAuth["Apple Authentication Service"]
        GoogleAuth["Google Authentication Service"]
        FacebookAuth["Facebook Authentication Service"]
    end

    AccountData -.->|"User Data"| PostgreSQL
    NoticeData -.->|"Notice Data"| PostgreSQL
    AccountAPI -.->|"Service Registration"| Etcd
    NoticeAPI -.->|"Service Registration"| Etcd

    AppleDomain -.->|"Token Verification"| AppleAuth
    GoogleDomain -.->|"Token Verification"| GoogleAuth
    FacebookDomain -.->|"Token Verification"| FacebookAuth

    AccountBiz -.->|"Use"| JWT
    AccountBiz -.->|"Use"| AES
    AccountBiz -.->|"Use"| Password
    AccountBiz -.->|"Use"| Session

    classDef serviceStyle fill:#fff3e0,stroke:#f57c00,stroke-width:2px
    classDef securityStyle fill:#e8f5e8,stroke:#388e3c,stroke-width:2px
    classDef infraStyle fill:#fce4ec,stroke:#c2185b,stroke-width:2px
    classDef externalStyle fill:#f3e5f5,stroke:#4a148c,stroke-width:2px

    class AccountAPI,AccountBiz,AccountData,NoticeAPI,NoticeBiz,NoticeData,ServerAPI,ServerBiz,ServerData serviceStyle
    class JWT,AES,Password,Session,AppleDomain,GoogleDomain,FacebookDomain securityStyle
    class PostgreSQL,Redis,Etcd infraStyle
    class AppleAuth,GoogleAuth,FacebookAuth externalStyle
```

### Authentication Flow Details

**Complete User Authentication Flow:**

```mermaid
sequenceDiagram
    participant C as 🎮 Game Client
    participant L as 🔐 Lares
    participant TP as 🌐 Third-party Platform
    participant OA as 🔐 Native Account System
    participant J as 🔰 Janus
    participant R as ⚙️ Roma Service

    Note over C,R: Method 1: Third-party Platform Login
    C->>L: 1.1 Send third-party login request
    L->>TP: 1.2 Verify third-party token
    TP-->>L: 1.3 Return user information
    L->>L: 1.4 Generate/update user account
    L->>L: 1.5 Generate Account Token + Session
    L-->>C: 1.6 Return Account Token + Session

    Note over C,R: Method 2: Native Account Registration/Login
    C->>L: 2.1 Send register/login request (username + password)
    L->>OA: 2.2 Verify account credentials
    OA-->>L: 2.3 Return verification result
    L->>L: 2.4 Generate/update user account
    L->>L: 2.5 Generate Account Token + Session
    L-->>C: 2.6 Return Account Token + Session

    Note over C,R: Method 3: Session Quick Login
    C->>L: 3.1 Send Session login request
    L->>OA: 3.2 Verify Session validity
    OA-->>L: 3.3 Session verification passed
    L->>L: 3.4 Generate new Account Token
    L-->>C: 3.5 Return Account Token

    Note over C,R: Method 4: Session Renewal (Independent Operation)
    C->>L: 4.1 Send Session renewal request
    L->>OA: 4.2 Verify Session validity
    OA-->>L: 4.3 Session verification passed
    L->>L: 4.4 Extend Session validity
    L-->>C: 4.5 Return new renewed Session

    Note over C,R: Game Connection Phase
    C->>J: 5.1 Establish TCP connection
    C->>J: 5.2 Send handshake request (with Token)
    J->>J: 5.3 Verify Account Token
    J-->>C: 5.4 Handshake success response

    Note over C,R: Game Interaction Phase
    C->>J: 6.1 Send game protocol
    J->>R: 6.2 Forward as gRPC call
    R->>R: 6.3 Process game logic
    R-->>J: 6.4 Return processing result
    J-->>C: 6.5 Forward game response
```

## Core Concepts

### 🔑 Session Mechanism

Session is the player login identifier cached on the client side, used to maintain user login status:

```proto
message Session {
  int64 account_id = 1;    // Account ID
  int64 timeout = 2;       // Expiration timestamp
  string key = 3;          // Random string
}
```

**Features:**
- 🕒 **Auto Expiration**: Ensures security, prevents long-term abuse
- 🔐 **Secure Storage**: Encrypted protection, prevents session hijacking
- 🔄 **Flexible Renewal**: Supports extending validity period
- 📱 **No Repeated Login**: Improves user experience

### 🎫 AuthToken Authentication Token

AuthToken is the verification information carried by the client when handshaking with the Janus gateway, containing complete user identity and routing information:

```proto
message AuthToken {
  string rand = 1;         // Random string for replay attack prevention
  string color = 2;        // Color identifier
  int64 account_id = 3;    // Account ID
  int64 server_id = 4;     // Server ID
  int64 timeout = 5;       // Expiration timestamp
  int32 location = 6;      // Location information
  OnlineStatus status = 7; // Access identifier
  bool unencrypted = 8;    // Whether to disable encryption for this connection
}
```

**Features:**
- 🔒 **Secure Transmission**: Encrypted protection, ensures data security
- 🔄 **Complete Information**: Contains user connection information, no additional queries needed
- 🛡️ **Attack Prevention**: Ensures token uniqueness and security
- 🎯 **Smart Routing**: Supports load balancing and distribution
- ⚡ **Fast Verification**: Gateway independent verification, faster response
- 📍 **Status Tracking**: Supports distributed game logic

## Service Modules

Lares currently supports the following service modules:

| Module      | Status        | Description            | Functions                                                  |
| ----------- | ------------- | ---------------------- | ---------------------------------------------------------- |
| **Account** | ✅ Implemented | Account management     | User registration, login, third-party platform integration |
| **Notice**  | ✅ Implemented | Announcement system    | Notice publishing, management, client push                 |
| **Server**  | 🔮 Planned     | Game server management | Game server creation, management, load balancing           |

### Authentication Support

| Authentication Method | Status         | Description                   | Features                                        |
| --------------------- | -------------- | ----------------------------- | ----------------------------------------------- |
| **Username/Password** | ✅ Full Support | Traditional account reg/login | Secure encryption, password strength validation |
| **Apple Sign In**     | ✅ Full Support | Apple official login          | Supports Web/App dual platform                  |
| **Google OAuth**      | ✅ Full Support | Google account login          | Standard OAuth2 flow                            |
| **Facebook Login**    | ✅ Full Support | Facebook social login         | Quick social access                             |

## Technology Stack

Lares uses the following core technologies:

| Technology/Component | Purpose                      | Version  |
| -------------------- | ---------------------------- | -------- |
| **Go**               | Primary development language | 1.27.5+    |
| **go-kratos**        | Microservice framework       | v3.0.0   |
| **gRPC**             | Inter-service communication  | v1.73.0  |
| **Protobuf**         | Data serialization           | v1.36.6  |
| **etcd**             | Service discovery & registry | v3.6.1   |
| **PostgreSQL**       | Main database                | v5.7.5   |
| **OpenTelemetry**    | Distributed tracing          | v1.37.0  |
| **Prometheus**       | Monitoring system            | v1.22.0  |
| **Google Wire**      | Dependency injection         | v0.6.0   |
| **JWT**              | Token verification           | v4.5.2   |
| **Argon2**           | Password hashing             | Built-in |

## Quick Start

### Requirements

- **Go 1.27.5+** - Primary development language
- **PostgreSQL 13+** - Main database
- **etcd 3.5+** - Service discovery and configuration center
- **protoc** - Protocol Buffers compiler

### Installation

```bash
# 1. Clone the project
git clone --recurse-submodules https://github.com/go-pantheon/lares.git
cd lares

# 2. Install repository hooks
python3 -B tools/quality.py install

# To download and install code generators separately, run make install-generators

# 3. Install dependencies
go mod download
```

### Configuration

```bash
# 1. Copy all three tracked configuration templates
mkdir -p app/account/configs
cp app/account/configs.tmpl/config.yaml app/account/configs/config.yaml
cp app/account/configs.tmpl/registry.yaml app/account/configs/registry.yaml
cp app/account/configs.tmpl/secret.yaml app/account/configs/secret.yaml

# 2. Supply external connections, credentials, and host settings via PANTHEON_* env vars
#    or by editing your local untracked app/account/configs/*.yaml files.
```

> Account does not bundle database connections, Redis addresses, or encryption keys. Missing required fields or unregistrable addresses fail startup/registration. Each running `account` instance also requires an exclusive private control directory `/run/pantheon/control` (`0700`, socket `ops.sock` `0600`) and must not share it with `notice` or another instance.

**Key Configuration & Registration Contract:**

- **Health & Business Ports**: `server.health` listens on `0.0.0.0:8000` (serving `/readyz`, excluded from etcd discovery). Business HTTP listens on `${POD_IP}:8100` and business gRPC listens on `${POD_IP}:9100` (legacy `8001`/`9001` and unspecified `0.0.0.0` business registration addresses are rejected).
- **Required Environment Variables / Local Values**:
  - `PANTHEON_NODE` (lowercase DNS label, e.g. `account-0`) and `PANTHEON_POD_IP` (non-unspecified IP, e.g. `127.0.0.1` for local dev or cluster Pod IP)
  - `PANTHEON_POSTGRES_SOURCE` and `PANTHEON_POSTGRES_DATABASE` (account table must be pre-initialized via the one-shot `PANTHEON_SCHEMA_MODE=init` Job; normal startup runs read-only `verify`)
  - `PANTHEON_REDIS_ADDR` (and `PANTHEON_REDIS_PASSWORD` if Redis auth is enabled)
  - `PANTHEON_TOKEN_KEY`, `PANTHEON_SESSION_KEY`, `PANTHEON_PLATFORM_KEY` (16, 24, or 32 bytes each; 32 bytes recommended; `token_key` must match Janus `account_aes_key`)
  - `registry.yaml` (`etcd.endpoints`, optionally `PANTHEON_ETCD_ENDPOINT` for single-node local dev or 1–16 endpoints with `PANTHEON_ETCD_CLUSTER_ID` for multi-endpoint etcd)
  - OAuth `platform` fields (`apple.aud_app`/`aud_web`, `google`, `facebook`) default to empty strings in `DEV` (mock clients); real credentials are required for non-`DEV` profiles.

```yaml
# app/account/configs/config.yaml (excerpt)
label:
  service: "${SERVICE:lares.account.interface}"
  profile: "${PROFILE:DEV}"
  version: "${VERSION:v0.0.1}"
  color: "${COLOR:local}"
  zone: 1
  node: "${NODE}"
  language: "${LANGUAGE:en}"
server:
  health: 0.0.0.0:8000
  http:
    network: tcp
    addr: "${POD_IP}:8100"
    timeout: 5s
  grpc:
    network: tcp
    addr: "${POD_IP}:9100"
    timeout: 5s
data:
  postgresql:
    source: "${POSTGRES_SOURCE}"
    database: "${POSTGRES_DATABASE}"
  redis:
    addr: "${REDIS_ADDR}"
    password: "${REDIS_PASSWORD:}"
    cluster: false
    dial_timeout: "${REDIS_DIAL_TIMEOUT:1s}"
    read_timeout: "${REDIS_READ_TIMEOUT:0.5s}"
    write_timeout: "${REDIS_WRITE_TIMEOUT:0.5s}"

# app/account/configs/registry.yaml
etcd:
  endpoints:
    - "${ETCD_ENDPOINT:localhost:2379}"
  username: "${ETCD_USERNAME:}"
  password: "${ETCD_PASSWORD:}"

# app/account/configs/secret.yaml (top-level keys)
token_key: "${TOKEN_KEY}"
session_key: "${SESSION_KEY}"
platform_key: "${PLATFORM_KEY}"
```

### Start Services

```bash
# 1. Generate code
make generate

# 2. Build service
make build

# 3. Start account service (after initializing schema and setting PANTHEON_* vars)
make run app=account

# 4. Start notice service
make run app=notice
```

### Service Verification

```bash
# Check readiness on the health port
curl -i http://127.0.0.1:8000/readyz

# Check service status on the registered HTTP port (8100)
curl http://127.0.0.1:8100/accounts/v1/dev/ping

# Test user registration
curl -X POST http://127.0.0.1:8100/accounts/v1/username/register \
  -H "Content-Type: application/json" \
  -d '{
    "username": "testuser",
    "password": "SecurePassword123!",
    "color": "blue"
  }'
```

## API Documentation

### Account Management Interface

#### User Registration
```http
POST /accounts/v1/username/register
Content-Type: application/json

{
  "username": "player123",
  "password": "SecurePassword123!",
  "color": "blue"
}

# Response Example
{
  "info": {
    "account_id": "encoded_account_id",
    "register": true,
    "token": "encrypted_auth_token",      # AuthToken, for gateway handshake
    "token_timeout": 1704067200,
    "session": "encrypted_session",       # Session, client cache
    "session_timeout": 1704153600,
    "state": "random_state_string"
  }
}
```

#### User Login
```http
POST /accounts/v1/username/login
Content-Type: application/json

{
  "username": "player123",
  "password": "SecurePassword123!",
  "color": "blue"
}

# Response Example
{
  "info": {
    "account_id": "encoded_account_id",
    "register": false,
    "token": "encrypted_auth_token",      # AuthToken, for gateway handshake
    "token_timeout": 1704067200,
    "session": "encrypted_session",       # Session, client cache
    "session_timeout": 1704153600,
    "state": "random_state_string"
  }
}
```

#### Third-party Login
```http
# Apple Login
POST /accounts/v1/apple/login
Content-Type: application/json

{
  "token": "apple_id_token",
  "color": "blue"
}

# Google Login
POST /accounts/v1/google/login
Content-Type: application/json

{
  "token": "google_id_token",
  "color": "blue"
}

# Facebook Login
POST /accounts/v1/fb/login
Content-Type: application/json

{
  "token": "facebook_access_token",
  "color": "blue"
}
```

#### Get Game Token
```http
POST /accounts/v1/token
Content-Type: application/json

{
  "account_id": "encoded_account_id",
  "session": "encrypted_session_token",
  "color": "blue"
}
```

#### Refresh Session
```http
POST /accounts/v1/refresh
Content-Type: application/json

{
  "account_id": "encoded_account_id",
  "session": "current_session_token"
}
```

### Notice System Interface

#### Get Notice List
```http
GET /notices/v1/list
Content-Type: application/json

{
  "page": 1,
  "size": 10
}
```

## Contributing

We welcome contributions! Please follow the process below:

1. Fork the project
2. Create a feature branch (`git checkout -b feature/amazing-feature`)
3. Commit your changes (`git commit -m 'Add amazing feature'`)
4. Push to the branch (`git push origin feature/amazing-feature`)
5. Create a Pull Request

### Development Standards

- Follow Go official code standards
- Use `golangci-lint` for code checking
- Write unit tests, ensure code coverage > 80%
- Update relevant documentation and API descriptions
- Ensure CI/CD pipeline passes

## License

This project is open sourced under the [MIT License](https://github.com/go-pantheon/lares/blob/main/LICENSE).

---

<div align="center">
✨ **Lares Game Account Authentication Service** - Your passport to enter the gaming world

🏛️ _Part of the go-pantheon ecosystem_ 🏛️
</div>

## Development checks

Run `python3 -B tools/check.py quick` from the repository root. See [check prerequisites and commands](docs/conventions.md) and [repository layout](docs/architecture.md).

Run `python3 -B tools/quality.py licenses` with `go-licenses` v2.0.1 to check dependencies. Use `make license-report` for [local reports](.hack/LICENSE-CHECK.md).
