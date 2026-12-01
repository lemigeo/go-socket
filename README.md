# go-socket

Go로 만든 소켓 게임 서버의 기본 골격입니다. 클라이언트 접속을 받는 **게이트웨이**, 로그인 후 대기하며 방을 관리하는 **로비 서버**, 게임 로직을 돌리는 **게임 서버**가 분리되어 있고, 클라이언트와는 **TCP + Protobuf**로 통신하며 **메시지 ID로 핸들러를 찾아 호출**합니다. 외부 의존성은 공식 protobuf 라이브러리(`google.golang.org/protobuf`) 하나입니다.

```
                                                          ┌──TCP(링크 프레임)──▶ [Lobby Server] ──▶ MySQL(room)
[클라이언트] ──TCP(길이 프레임 + protobuf, 로그인 후 AES-GCM)──▶ [Gateway] ┤       로그인 후 대기 · 방 생성/참가/퇴장 · 게임 시작
                                         로그인·하트비트·          │                     │
                                         레이트리밋·중계           │                     ├─ 유저 위치·게임 서버 목록·방 멤버 ──▶ Redis
                                                                  │                     └─ 방 생성 요청(TCP, 참석자 목록) ──┐
                                                                  │                                                        ▼
                                                                  └─(Redis에서 찾은 주소로)TCP(링크 프레임)──▶ [Game Server]
                                                                                              Room(방당 goroutine 1개) · 틱 시뮬레이션
                                                                                              시작 시 자기 이름·IP·방 수를 Redis에 등록
```

- 게이트웨이는 로비 서버 주소(`-lobby`)만 고정으로 알고, 게임 서버는 클라이언트가 `ENTER_GAME_REQ`를 보낼 때 Redis의 유저 위치(`user:<id>`)와 서버 목록에서 찾아 연결합니다. 그래서 게이트웨이도 Redis에 접속합니다(`-redis`).
- 로비 서버는 게임 서버에 방 생성을 직접 요청하고(`KindCreateRoom`), 다른 로비 서버에 붙은 참가자에게는 Redis inbox로 알림을 전달합니다.

로그인한 클라이언트는 먼저 **로비 서버**에서 대기합니다(`WELCOME_RES`는 로비가 보냅니다). 방을 만들거나 참가하면 **대기방**에 자리가 잡히고(`JOINED_RES`), 방을 만든 사람이 `START_GAME_REQ`를 보내면 로비가 게임 서버를 골라 방을 만들게 하고 참가자를 그리로 보냅니다. 게임 방에 들어가면 게이트웨이가 그 세션을 **게임 서버**에 붙이고 이후 방 메시지(1100–1199)를 게임 서버로 보냅니다. `LEAVE_ROOM_REQ`나 접속 종료로 나가면 다시 로비로 돌아옵니다. 자세한 순서는 아래 "게임 시작" 절에 있습니다.

## 구조

```
proto/game.proto   클라이언트 ↔ 서버 메시지 계약(메시지 ID enum 포함)
cmd/
  gateway/         게이트웨이 실행 파일
  lobbyserver/     로비 서버 실행 파일
  gameserver/      게임 서버 실행 파일
  testclient/      터미널용 TCP+protobuf 테스트 클라이언트
internal/
  pb/              protoc가 생성한 메시지 타입(game.pb.go) + 메시지 ID 상수/레지스트리(pb.go)
  packet/          클라이언트 TCP 프레임 읽기/쓰기(평문 + 암호화)
  secure/          키 교환(X25519), 키 파생(HKDF), 패킷 암호화(AES-GCM)
  router/          메시지 ID → 핸들러 라우터(제네릭, 미들웨어, fallback)
  link/            게이트웨이 ↔ 로비·게임 서버 프레임, 비동기 전송 큐, 로비 → 게임 서버 방 생성 요청
  registry/        Redis 기반 공유 상태: 유저 위치, 게임 서버 등록·방 수, 방 멤버, 로비 inbox (메모리 구현 포함)
  redis/           표준 라이브러리만 쓰는 RESP Redis 클라이언트 (redistest: 테스트용 가짜 서버)
  gateway/         TCP 세션, 인증(Authenticator), 게이트웨이 라우터, 로비 링크 재연결, Redis로 찾는 게임 서버 링크
  lobby/           로비 서버: 세션 대기, 방 목록/생성/참가/퇴장, 대기방 업데이트, 게임 시작, 방 상태를 store에 비동기 저장
  game/            게임 서버: Hub(세션·방 관리), Room(게임 인스턴스)
  store/           room 저장소(MySQL / 메모리), DB 작업 Worker
  e2e/             게이트웨이 + 로비 서버 + 게임 서버를 프로세스 내에서 띄우는 테스트 (integration 태그: 실제 Redis·MySQL)
db/schema.sql      room 테이블 생성 스크립트
```

## 사전 준비 (macOS)

Go 1.23 이상과 Homebrew가 설치되어 있다고 가정합니다.

```bash
# 1. protobuf 컴파일러(protoc)
brew install protobuf
protoc --version

# 2. Go용 protoc 플러그인 (~/go/bin 이 PATH에 있어야 합니다)
go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
export PATH="$PATH:$(go env GOPATH)/bin"        # ~/.zshrc 에 추가해 두면 계속 적용됩니다
protoc-gen-go --version

# 3. 프로젝트 의존성 (go.mod 에 이미 들어 있으므로 처음 받을 때 한 번만)
go mod download
```

`protoc`과 `protoc-gen-go`는 `proto/game.proto`를 수정할 때만 필요합니다. 서버를 실행하거나 테스트만 한다면 `go mod download`(또는 `go run`/`go test`가 자동으로 받는 것)로 충분합니다.

## 로비 서버와 MySQL

로비 서버는 **여러 대**를 띄울 수 있으므로 방 목록의 기준은 MySQL이고, 로비 서버는 방 정보를 메모리에 두지 않습니다. 정합성이 필요한 변경은 전부 **하나의 SQL 문**입니다.

| 동작 | SQL |
|---|---|
| 방 목록 | `status = 1`인 방 조회(`ORDER BY id LIMIT`, 기본 100개) |
| 방 생성 | `INSERT`(participants=1, status=1). **방 ID는 `room.id`(AUTO_INCREMENT)** 이고, INSERT가 끝나야 방이 생깁니다. |
| 방 참가 | `UPDATE ... SET participants = participants + 1 WHERE id = ? AND status = 1 AND participants < 정원` (정원은 마지막 자리를 두 로비가 동시에 차지하지 못하게 이 조건으로 보장). 게임이 시작된 방(status 2)은 `ERR_GAME_STARTED` |
| 게임 시작 | `UPDATE ... SET status = 2 WHERE id = ? AND uid = ? AND status = 1`. 방장 확인과 상태 확인이 한 문장이라 로비가 여러 대여도 한 번만 성공합니다. 실패하면 `SELECT`로 이유(없는 방 / 방장 아님 / 이미 시작)를 구분합니다. |
| 시작 취소 | 게임 서버를 못 찾으면 `UPDATE ... SET status = 1 WHERE id = ? AND status = 2` (이미 비활성이 된 방은 그대로) |
| 퇴장 (대기방) | `UPDATE ... SET participants = participants - 1 WHERE id = ? AND status = 1`, 마지막 사람이면 같은 UPDATE에서 `status = 0` (행은 지우지 않음). 게임 중(status 2)이면 아무것도 바꾸지 않고 `ERR`도 보내지 않습니다(무시). |
| 방장 퇴장 (대기방) | `UPDATE ... SET status = 0, participants = 0 WHERE id = ? AND status = 1`. 게임 중이면 무시. |
| 접속 종료 | 대기방이면 위와 같고(방장이면 방 해산), 게임 중인 방이면 `participants - 1`만 합니다. |

`status`는 요청하신 0(비활성), 1(활성)에 **2(게임 중)** 를 추가했습니다. 컬럼 타입은 그대로라 스키마 변경은 없습니다. `status`가 2인 방은 방 목록과 참가에서 빠집니다.

- 로비 서버는 **시작할 때 `room` 테이블을 건드리지 않습니다**(다른 로비의 방일 수 있음).
- DB 작업은 로비마다 별도 goroutine 하나가 순서대로 실행하므로 로비 루프는 DB를 기다리지 않고, 한 플레이어의 요청(퇴장 → 참가)은 순서가 지켜집니다. 결과는 이벤트로 돌아와 응답합니다.
- 정원은 테이블에 컬럼이 없어 로비 서버 설정(`-max-room-players`, 기본 8)이 **모든 방에 동일하게** 적용됩니다. `CreateRoomReq.max_players`는 무시됩니다. 방마다 다르게 하려면 `max_players` 컬럼이 필요합니다.
- 로비 서버를 정상 종료하면(SIGTERM) 접속 중이던 플레이어의 자리를 모두 반환합니다. **비정상 종료(kill -9, 장애)** 시에는 그 플레이어들의 자리가 `participants`에 남습니다. 해결하려면 로비 인스턴스별 하트비트/TTL이 필요합니다(아직 없음).
- 중복 로그인 차단은 한 로비 안에서만 동작합니다. 같은 플레이어가 다른 로비로 접속하면 감지하지 못합니다.

`uid`에는 **방을 만든 플레이어 ID를 숫자로 해석한 값**이 들어갑니다. 숫자가 아닌 ID(예: 개발용 `alice`)는 0입니다. 실제 서비스에서는 로그인 서버가 숫자 유저 ID를 토큰에 넣어 주세요.

테이블 생성(테스트 환경 MySQL 포트 4406):

```bash
mysql -h 127.0.0.1 -P 4406 -u <user> -p < db/schema.sql      # DB go_socket + room 테이블
```

MySQL 드라이버(`github.com/go-sql-driver/mysql`)는 처음 한 번 받아야 합니다(`go.mod`/`go.sum`에 추가).

```bash
go get github.com/go-sql-driver/mysql
```

`-dsn`(또는 `$LOBBY_DSN`)을 주지 않으면 그 프로세스 안에서만 쓰는 메모리 방 목록으로 시작합니다(개발용, 다른 로비와 공유되지 않음).

## Redis 서버 등록과 유저 위치

로비 서버와 게임 서버는 Redis에 상태를 기록합니다. 주소를 주지 않으면 프로세스 안의 메모리 구현을 쓰므로 Redis 없이도 실행됩니다.

| 환경 변수 | 대상 | 설명 |
| --- | --- | --- |
| `LOBBY_SERVER_NAME` | 로비 | 서버 이름 (기본값: 호스트 이름) |
| `GAME_SERVER_NAME` | 게임 | 서버 이름 (기본값: 호스트 이름) |
| `GAME_SERVER_IP` | 게임 | Redis에 등록할 IP (기본값: 첫 번째 로컬 IPv4) |
| `REDIS_ADDR` | 둘 다 | Redis 주소, 예: `127.0.0.1:6379` |
| `REDIS_PASSWORD` | 둘 다 | 비밀번호 |
| `REDIS_DB` | 둘 다 | DB 번호 |

키 구성:

- `user:<id>`: hash, `type`(lobby 또는 game), `server`(서버 이름), `lobby`(로그인한 로비 서버 이름. 게임 중에도 남겨 두어 돌아갈 곳을 압니다)
- `server:game:<name>`: hash, `type`, `name`, `ip`, `port`, `max_rooms`, `rooms`(지금 호스팅하는 방 수)
- `servers:game`: 등록된 게임 서버 이름 set
- `room:<방 ID>:members`: set, 대기방에 있는 플레이어 ID (게임 시작 때 참석자 목록이 됩니다)
- `lobby:<이름>:inbox`: list, 다른 로비 서버가 남긴 "이 플레이어를 방으로 보내라"는 알림(JSON). 로비는 100ms마다 자기 inbox를 비웁니다.

동작:

- 유저가 로비에 들어오면 `type=lobby`입니다. 게임이 시작되면 **로비 서버가** 참가자를 `type=game`, 그 게임 서버 이름으로 바꿉니다. 방을 나가면 다시 lobby, 접속이 끊기면 `user:<id>`를 삭제합니다.
- 게임 서버는 시작할 때 이름, IP, 포트, 최대 룸 수(`-max-rooms`)를 등록하고, 방이 생기거나 닫힐 때마다 `rooms`를 갱신합니다. 등록에 실패하면 시작하지 않고, 정상 종료할 때 등록을 지웁니다.
- 게이트웨이도 Redis를 읽습니다. `ENTER_GAME_REQ`를 받으면 `user:<id>`에서 게임 서버 이름을, `server:game:<name>`에서 주소를 찾아 그 서버에 링크를 열고 붙입니다(`-redis` 필요).
- TTL과 하트비트가 없어서 프로세스가 비정상 종료되면 키가 남습니다.

```bash
LOBBY_SERVER_NAME=lobby-1 REDIS_ADDR=127.0.0.1:6379 go run ./cmd/lobbyserver
GAME_SERVER_NAME=game-1 GAME_SERVER_IP=10.0.0.5 REDIS_ADDR=127.0.0.1:6379 go run ./cmd/gameserver
```

## 게임 시작

```
방장 ── START_GAME_REQ ──▶ 로비 서버
  1. 검증: 대기방에 있는지 / 방장인지 / 이미 시작 중이 아닌지, 그리고 DB에서 status 1→2 (방장·상태 확인 포함)
  2. Redis에서 대기방 멤버 목록과 게임 서버 목록을 읽음
  3. rooms가 적은 게임 서버부터 차례로 방 생성 요청(KindCreateRoom + 참석자 목록).
     가득 찼거나 응답이 없으면 다음 서버, 모두 안 되면 ERR_NO_GAME_SERVER 와 함께 status 를 1로 되돌림
  4. 아직 대기방에 남아 있는 참석자의 Redis 상태를 type=game, server=<게임 서버 이름>으로 변경
  5. 참석자마다 MOVE_TO_ROOM_NOTI(RoomInfo). 다른 로비 서버에 붙은 사람은 그 로비의 inbox를 거칩니다.

클라이언트 ── ENTER_GAME_REQ ──▶ 게이트웨이 (Redis로 게임 서버를 찾아 Enter(플레이어 ID) 전달)
  게임 서버: 참석자 → ENTER_GAME_RES(JoinedRes)
            아니면 → Redis 상태를 로비로 되돌리고 MOVE_TO_LOBBY_NOTI
```

게임 서버는 방 생성 요청을 받을 때 방 ID, 참석자 목록(비어 있거나 중복·정원 초과이면 거절), 서버의 최대 룸 수를 먼저 확인하고, 같은 요청이 다시 오면(응답이 유실된 경우) 같은 참석자일 때만 성공으로 응답합니다. 참석자는 **예약**을 받고, 입장하면 예약이 소진됩니다. `-reserve-ttl`(기본 30초) 안에 들어오지 않으면 예약이 끝나고 그 사람의 Redis 상태는 로비로 돌아갑니다. 방은 안에 사람이 없고 기다릴 사람도 없을 때 닫힙니다.

## 대기방 이벤트

대기방(status 1)에서 로비 서버가 하는 일입니다. 멤버 목록은 Redis `room:<id>:members`, 각 멤버가 붙은 로비는 `user:<id>`의 lobby 값에서 읽고, 다른 로비 서버에 붙은 멤버에게는 그 로비의 inbox로 전달합니다.

| 상황 | 동작 |
|---|---|
| 누군가 참가 | 방의 모든 멤버(참가자 본인 포함)에게 `ROOM_UPDATE_NOTI`(RoomInfo, 새 인원 수). 참가자 본인은 `JOINED_RES`를 먼저 받습니다. 방을 만든 직후(혼자)에는 보내지 않습니다. |
| 멤버가 `LEAVE_ROOM_REQ` 또는 접속 종료 | 나간 사람은 `LEFT_RES`(접속 종료면 없음), 남은 멤버 모두에게 `ROOM_UPDATE_NOTI` |
| 방장이 `LEAVE_ROOM_REQ` 또는 접속 종료 | DB에서 방을 비활성(status 0)으로 바꾸고, 방장은 `LEFT_RES`, 나머지 멤버는 모두 `ROOM_CLOSED_NOTI`(RoomInfo)를 받고 방에서 나간 상태가 됩니다. Redis 멤버 목록도 비웁니다. |
| 방 상태가 2(게임 중)일 때 `LEAVE_ROOM_REQ` | 무시합니다(응답·상태 변경 없음). 방장도 같습니다. 상태 확인은 DB의 조건부 UPDATE가 하므로 로비 서버가 여러 대여도 같습니다. |

`ROOM_UPDATE_NOTI` 본문은 `RoomInfo`라서 인원 수만 있고 멤버 목록은 없습니다.

## 실행

```bash
go run ./cmd/lobbyserver -listen :9100 -dsn 'user:pass@tcp(127.0.0.1:4406)/go_socket' -debug   # 터미널 1: 로비 서버
go run ./cmd/gameserver -listen :9000 -debug                                                  # 터미널 2: 게임 서버
go run ./cmd/gateway -listen :7000 -lobby 127.0.0.1:9100 -dev -debug                           # 터미널 3: 게이트웨이 (-dev: 개발용 인증)
go run ./cmd/testclient -addr 127.0.0.1:7000 -player alice                                    # 터미널 4
go run ./cmd/testclient -addr 127.0.0.1:7000 -player bob                                      # 터미널 5
```

게임 서버는 Redis로 찾기 때문에 **세 프로세스 모두 같은 Redis를 가리켜야** 합니다(`REDIS_ADDR` 또는 `-redis`). 게임 서버를 여러 대 띄울 때는 `GAME_SERVER_NAME`을 서버마다 다르게 주세요.

로비 서버를 여러 대 띄우려면 같은 `-dsn`으로 포트만 달리 실행하고(게이트웨이마다 `-lobby`로 하나씩 지정), 로비 서버가 죽으면 그 로비에 붙은 게이트웨이는 모든 접속을 끊고 새 접속을 거절합니다. 게임 서버가 죽으면 **그 서버의 게임에 들어가 있던 클라이언트만** 끊기고, 로비에서 대기 중인 클라이언트는 유지됩니다(그 서버가 등록에서 빠지면 게임 시작은 다른 서버로 갑니다. 서버가 없으면 `ERR_NO_GAME_SERVER`).

테스트 클라이언트는 접속 즉시 `LoginReq`를 보내고 15초마다 하트비트를 보냅니다. 명령: `rooms`, `create [이름] [최대인원]`, `join <room_id>`, `start`(방장), `enter`(이동 알림을 받은 뒤), `leave`, `move <dx> <dy>`, `chat <text>`, `hb`, `raw <id> [hex]`, `quit`. 받은 패킷은 `<- JOINED_RES {...}`처럼 메시지 이름과 JSON으로 출력됩니다(`-quiet`: 상태/하트비트 숨김).

```
alice> create arena 4          # 대기방 생성 (JOINED_RES)
bob>   rooms
bob>   join 1                       # 방 ID는 DB의 숫자 ID
alice> start                   # 방장만. 둘 다 MOVE_TO_ROOM_NOTI를 받음
alice> enter                   # ENTER_GAME_RES
bob>   enter
alice> move 1 0                # 이동 의도(서버가 위치를 계산해 STATE_NOTI 브로드캐스트)
alice> raw 4242                # 임의 ID 전송 → ERROR_RES(UNKNOWN_MESSAGE) 확인
```

## 와이어 포맷

클라이언트 ↔ 게이트웨이 (big endian):

```
| length u32 | msg_id u16 | protobuf payload ... |
```

`length`는 `msg_id + payload` 바이트 수입니다. TCP는 바이트 스트림이므로 패킷이 쪼개지거나 붙어서 와도 `packet.Read`가 재조립합니다. 길이는 메모리를 할당하기 전에 상한(기본 4KB)과 비교합니다.

로그인이 성공한 뒤(`LOGIN_RES` 다음 패킷부터)는 모든 패킷이 암호화됩니다.

```
| length u32 | AES-GCM( msg_id u16 | payload ... ) + tag 16B |
```

`length`는 암호문 크기이고 AAD로 인증되므로 변조하면 복호화가 실패합니다. `msg_id`도 암호화 대상입니다.

게이트웨이 ↔ 로비/게임 서버 링크: `| length u32 | kind u8 | session u64 | msg_id u16 | payload |` (`kind`: Connect / Disconnect / Data / Enter / Leave / CreateRoom / CreateRoomRes). 게이트웨이는 게임 메시지를 해석하지 않고 `msg_id`와 payload를 그대로 전달합니다. `Enter`(게이트웨이→게임)는 인증된 플레이어 ID만 담아 "이 세션이 입장을 요청했다"고 알립니다. `Leave`는 게이트웨이→로비/게임이면 방을 나갔다는 알림이고, 게임→게이트웨이이면 게임 서버가 입장을 거절해 세션이 로비에 남는다는 뜻입니다. `CreateRoom`(로비→게임)은 방 ID·이름·정원·참석자 목록을 담은 방 생성 요청이고, 게임 서버는 같은 연결로 상태 1바이트(`CreateRoomRes`: 0 성공 / 1 가득 참 / 2 잘못된 요청 / 3 같은 방 ID에 다른 참석자)를 답합니다. 로비는 요청마다 짧은 연결을 따로 엽니다.

## 메시지 ID와 핸들러

ID 대역으로 담당 계층이 정해집니다.

| 대역 | 담당 | 라우터 |
|---|---|---|
| 1–999 | 게이트웨이 | `gateway.Server.routes` |
| 1000–1099 | 로비 | `lobby.Lobby.routes` (로비 서버). `ENTER_GAME_REQ`(1020)만 게이트웨이가 직접 처리하고, 게임 서버가 응답(`ENTER_GAME_RES` 1021, `MOVE_TO_LOBBY_NOTI` 1019)합니다 |
| 1100–1199 | 방 | `game.Room.routes` (게이트웨이가 게임 서버로 보내고, 게임 서버가 플레이어의 방으로 전달) |

### 핸들러 추가하는 법

1. `proto/game.proto`의 `MsgId`에 ID를 추가하고 메시지를 정의합니다.
2. 코드를 다시 생성하고(아래 "Protobuf 코드 생성"), `internal/pb/pb.go`에 ID 상수와 `newMessage` 항목을 추가합니다(`TestMatchesProtoFile`이 생성 코드를 다시 만들지 않았거나 항목을 빠뜨린 경우를 잡아 줍니다).
3. 담당 계층의 생성자에서 등록합니다.

```go
r.Handle(pb.MsgMoveReq, router.Typed(r.onMove))          // 디코딩된 요청을 받는 핸들러
r.Handle(pb.MsgLeaveRoomReq, router.NoPayload(l.leave))   // 본문 없는 메시지
r.Use(requireLogin)                                       // 미들웨어(Handle보다 먼저)
r.Fallback(forward)                                       // 등록되지 않은 ID 처리

func (r *Room) onMove(s *Session, req *pb.MoveReq) error { ... }
```

- 핸들러가 `error`를 반환하면 호출한 쪽이 클라이언트에 `ERROR_RES`를 보냅니다. 클라이언트에 보여 줄 오류는 `fail(code, msg)`(게이트웨이는 연결까지 끊는 `failFatal`), 디코딩 실패는 자동으로 `BAD_MESSAGE`, 등록 안 된 ID는 `UNKNOWN_MESSAGE`, 그 외 예상 못 한 오류는 로그만 남기고 `INTERNAL`로 응답합니다(내부 정보 노출 방지).
- 같은 ID를 두 번 등록하거나 `Handle` 뒤에 `Use`를 호출하면 시작 시점에 panic으로 바로 드러납니다.
- 등록은 서버 시작 시 끝내고 이후에는 읽기 전용이라 `Dispatch`에 락이 없습니다.

## 인증

게이트웨이는 인증 설정이 없으면 시작하지 않습니다. 클라이언트는 연결 후 **첫 메시지로 `LoginReq`**를 보내야 하고(기본 10초 이내), 그 전의 다른 메시지는 `NOT_LOGGED_IN`으로 연결이 종료됩니다.

- `-dev`: `LoginReq.token`을 플레이어 ID로 그대로 신뢰합니다. **로컬 개발 전용**입니다.
- `-secret <값>` (또는 `GATEWAY_SECRET`): HMAC-SHA256 서명 토큰을 검증합니다. 형식은 `<playerID>.<만료unix>.<hex 서명>`이고 로그인 서버에서 `gateway.HMACAuth.Issue`로 발급합니다. 테스트 클라이언트는 `-secret`을 주면 토큰을 직접 서명해 보냅니다.
- 다른 방식(JWT 등)은 `gateway.Authenticator` 인터페이스(`Authenticate(token string) (playerID, error)`)만 구현하면 됩니다.

**주의: 토큰은 키 교환 전에 평문으로 전송됩니다.** 로그인이 성공해야 키를 교환하는 구조라서 `LoginReq`는 암호화할 수 없습니다. 토큰을 엿본 공격자는 만료 전까지 그 토큰으로 로그인할 수 있으므로 토큰 TTL을 짧게(수십 초~수 분) 두고, 가능하면 로그인 서버가 1회용으로 발급하게 하세요. 이 부분은 게이트웨이 앞단에 SSL(TLS) 서버를 두어서 해결합니다. 아래 "메시지 암호화"의 "SSL 서버를 앞단에 두기"를 보세요.

## 메시지 암호화

로그인이 성공하면 클라이언트와 게이트웨이가 대칭키를 만들고, 그 뒤 모든 메시지를 암호화해서 주고받습니다(`internal/secure`).

```
클라이언트                                   게이트웨이
  임시 키쌍 생성
  LOGIN_REQ{token, client_pub} ─────────────▶ 토큰 인증
  (평문)                                       임시 키쌍 생성, ECDH → HKDF → 방향별 키 2개
  ◀──────────────────────────── LOGIN_RES{server_pub}   (평문, 마지막 평문 패킷)
  ECDH → HKDF → 같은 키 2개
  ◀════════ 이후 모든 패킷 AES-128-GCM ════════▶   (WELCOME_RES부터 암호화)
```

- **키 교환**: 연결마다 새로 만드는 임시 X25519 ECDH입니다. 연결당 한 번, 양쪽 합쳐 약 0.2ms이고, 연결마다 키가 달라서 나중에 키가 유출돼도 지난 통신은 안전합니다(전방 비밀성).
- **키 파생**: HKDF-SHA256으로 방향별 키(client→server, server→client)를 따로 만듭니다. 두 공개키를 salt에 넣어 이 교환에만 묶입니다. 방향이 다르면 키가 달라서 패킷을 되돌려 보내는 반사 공격도 통하지 않습니다.
- **패킷 암호화**: AES-128-GCM입니다. CPU의 AES 명령으로 처리되어 64바이트 패킷의 암호화+복호화가 약 0.2µs(힙 할당 0)입니다. 인증 태그가 변조도 막아 줘서 MAC을 따로 둘 필요가 없습니다.
- **nonce 비용 0**: nonce는 패킷 카운터이고 네트워크로 보내지 않습니다. TCP가 순서를 보장하므로 양쪽 카운터가 같이 움직입니다. 패킷당 오버헤드는 태그 16바이트뿐입니다. 변조·재전송·순서 뒤바뀜은 카운터가 어긋나서 복호화 실패로 잡히고, 이때 연결을 `BAD_MESSAGE`로 끊습니다.
- **구현 규칙**: 클라이언트는 `LOGIN_RES`를 받기 전에 다른 패킷을 보내면 안 됩니다(파이프라이닝 금지). 로그인 이후에 평문 패킷을 보내면 연결이 끊깁니다. `client_pub`이 없거나 잘못된 값(길이 오류, 저차수 점)이면 로그인이 거절됩니다.
- **범위**: 암호화는 클라이언트 ↔ 게이트웨이 구간입니다. 게이트웨이가 복호화한 뒤 로비 서버·게임 서버로는 평문 링크 프레임으로 전달합니다. 로비 서버 ↔ 게임 서버(방 생성 요청), 서버들 ↔ Redis, 로비 서버 ↔ MySQL도 모두 평문입니다. 이 구간 전부가 같은 사설망 안이라는 전제이고, 다른 네트워크를 지나면 그 구간도 TLS나 VPN이 필요합니다. 로비 서버가 게임 서버에 보내는 방 생성 요청에는 인증이 없으므로 게임 서버 포트도 내부망에서만 열어야 합니다.

**이 방식이 막지 못하는 것**
1. **능동적 중간자 공격(MITM)**: 서버를 인증하지 않는 키 교환이라서, 통신 내용을 읽는 것(도청)은 막아도 중간에서 패킷을 바꿔치기하는 공격자가 양쪽과 각각 키를 교환하면 뚫립니다. 막으려면 클라이언트 앱에 서버의 고정 공개키(또는 인증서)를 내장해 서버를 검증해야 합니다.
2. **평문 토큰**: 위 인증 항목 참고.
3. **키 교체 없음**: 키는 연결 수명 동안 유지됩니다. 카운터는 2^64까지 쓸 수 있어서 소진될 일은 없습니다.

위 1, 2번은 이 모듈 안에서 풀기 어려우므로 **게이트웨이 앞단에 SSL(TLS) 서버를 두어서 해결해야 합니다.** 아래 "SSL 서버를 앞단에 두기"를 보세요.

### SSL 서버를 앞단에 두기

실서비스에서는 클라이언트가 게이트웨이에 직접 접속하지 않고, **TLS를 종료하는 SSL 서버(L4 로드밸런서, 리버스 프록시)를 게이트웨이 앞에 두는 구성**을 전제로 합니다.

```
[클라이언트] ──TLS──▶ [SSL 서버 / L4 LB] ──TCP(사설망)──▶ [Gateway] ──링크(사설망)──▶ [Lobby Server] ──▶ MySQL
             인증서 검증·암호화          TLS 종료·헬스체크       인증·라우팅·            │
                                                              레이트리밋       │       └─▶ Redis ◀── [Game Server]
                                                                              └──링크(사설망)──▶ [Game Server]
                                                                                 (Redis에서 찾은 주소)
```

LB 앞(클라이언트 쪽)만 TLS이고, LB 뒤의 모든 구간(LB → 게이트웨이, 게이트웨이 → 로비·게임 서버, 로비 → 게임 서버, 서버 → Redis·MySQL)은 평문 TCP입니다. LB는 **게이트웨이 앞에만** 둡니다. 로비 서버와 게임 서버는 클라이언트가 직접 접속하지 않으므로 LB가 필요 없습니다.

| 문제 | 앞단 TLS로 해결되는지 |
|---|---|
| 서버 미인증(능동적 MITM) | 해결. 클라이언트가 LB의 서버 인증서를 검증합니다. 모바일 앱은 인증서/공개키 핀닝을 더하면 더 안전합니다. |
| 평문 토큰 | 해결. `LoginReq`가 TLS 안에서 전달됩니다. |
| 키 교체 없음 | 부분적으로 완화. TLS 1.3은 키 갱신(KeyUpdate)을 지원하지만 LB가 자동으로 수행한다는 보장은 없습니다. 연결 수명을 너무 길게 두지 않는 것이 현실적인 대응입니다. |

적용할 때 지켜야 할 것:

- **L4(TCP) 모드여야 합니다.** 이 프로토콜은 HTTP가 아니므로 HTTP 전용 LB(예: AWS ALB)로는 중계할 수 없습니다. TLS 리스너를 지원하는 TCP 로드밸런서(AWS NLB, GCP SSL 프록시 LB, nginx `stream` 모듈 등)를 사용하세요.
- **게이트웨이는 사설망에만 노출합니다.** LB와 게이트웨이 사이는 평문이므로 게이트웨이 포트는 보안 그룹/방화벽으로 LB에서 오는 트래픽만 허용하고, 인터넷에 직접 열지 않습니다. 로비 서버·게임 서버·Redis·MySQL 포트도 같은 사설망 안에서 서버끼리만 열어 두세요(게임 서버는 로비 서버와 게이트웨이, Redis는 세 서버, MySQL은 로비 서버). 게이트웨이를 직접 노출하면 이 문서의 "막지 못하는 것"이 그대로 남습니다.
- **TLS 1.2 이상**만 허용하고, 인증서 갱신은 LB 쪽에서 자동화합니다.
- **클라이언트 IP**: LB 뒤에서는 게이트웨이가 LB 주소를 봅니다. 게이트웨이는 접속 주소를 디버그 로그에만 쓰고 IP 기준 제한은 없습니다. IP 기준 제한이나 차단이 필요하면 LB의 PROXY protocol을 켜고 게이트웨이에서 읽도록 추가해야 합니다(미구현).
- **타임아웃**: LB의 유휴 타임아웃이 게이트웨이의 유휴 타임아웃(기본 60초)이나 클라이언트 하트비트 주기(권장 15초)보다 길어야 합니다. LB 헬스체크는 게이트웨이 포트로 TCP 연결만 확인하세요(헬스체크가 만든 연결은 로그인 타임아웃으로 정리됩니다). 배포 시에는 LB의 연결 드레이닝을 켜 두세요.
- 이 모듈의 암호화 계층(위 섹션)은 TLS가 있어도 꺼지지 않고, LB ↔ 게이트웨이 구간까지 한 번 더 보호하는 방어선으로 동작합니다. 대신 TLS와 이중 암호화가 되므로 CPU 비용이 아주 조금 더 듭니다.

## 설계 메모

- **상태는 한 goroutine이 소유**: Lobby와 각 Room은 자기 상태를 단독으로 읽고 쓰며 락이 없습니다. 바깥에서는 채널(inbox)로만 접근합니다. 방 인원은 Lobby가 직렬로 세고, 빈 방은 Lobby가 정리합니다.
- **느린 쪽이 전체를 막지 않음**: 클라이언트별 송신 큐와 링크 송신 큐가 가득 차면 해당 클라이언트(또는 링크)를 끊습니다. 브로드캐스트는 한 번만 인코딩하고 블로킹되지 않습니다.
- **서버 권위(authoritative)**: 클라이언트는 이동 의도만 보내고 위치는 서버가 계산합니다. 클라이언트가 보낸 ID는 쓰지 않고 인증된 `player_id`만 사용합니다. NaN/Inf 이동값은 거절합니다.
- **중복 로그인**: 같은 player_id로 새로 접속하면 이전 연결에 `DUPLICATE_LOGIN`을 보내고 종료합니다.
- **게이트웨이 보호**: 패킷 크기 제한, 토큰 버킷 레이트리밋(기본 30/s, burst 60), 로그인 타임아웃(절대 시간이라 바이트를 조금씩 흘려 시간을 끌 수 없음), 유휴 타임아웃(기본 60초, 하트비트로 연장), 최대 접속자 수.
- **깔끔한 종료**: 오류로 연결을 끊을 때 큐를 비우고 `ERROR_RES`를 보낸 뒤 쓰기 방향만 닫고(FIN), 상대가 보낸 나머지 바이트는 버립니다. 읽지 않은 데이터가 남은 채로 소켓을 닫으면 RST로 오류 메시지가 사라질 수 있기 때문입니다.
- **링크 장애**: 게임 서버 링크가 끊기면 모든 클라이언트에 `SERVER_UNAVAILABLE`을 보내고 닫으며, 새 접속은 같은 오류로 거절하면서 지수 백오프로 재연결합니다.

## Protobuf 코드 생성

메시지 타입은 `proto/game.proto`에서 `protoc-gen-go`로 생성한 `internal/pb/game.pb.go`를 사용하고, 인코딩/디코딩은 공식 라이브러리(`proto.Marshal` / `proto.Unmarshal`)가 처리합니다. `game.pb.go`는 직접 수정하지 않습니다. `.proto`를 바꾸면 다시 생성합니다(사전 준비는 위 "사전 준비 (macOS)").

```bash
protoc -I proto --go_out=internal/pb --go_opt=paths=source_relative proto/game.proto
```

`internal/pb/pb.go`는 생성 코드 위의 얇은 계층입니다.

- `pb.Message`(= `proto.Message`), `pb.Marshal`, `pb.Unmarshal`, `pb.MustMarshal`. proto3 문자열은 UTF-8이어야 해서 `Marshal`은 잘못된 문자열이면 오류를 돌려줍니다. 상수나 이미 검증된 값으로 만든 메시지에만 `MustMarshal`을 씁니다.
- `MsgLoginReq` 같은 `uint16` 메시지 ID 상수(`MsgId` enum에서 파생)와 `ErrBadMessage` 같은 오류 코드 별칭
- ID → 메시지 타입 표(`pb.NewMessage`)와 `pb.MsgName`(로그용)
- `router.Typed`는 `proto.Unmarshal`로 요청을 디코딩합니다. 디코딩에 실패하면 `ErrBadPayload`로 감싸 `ERR_BAD_MESSAGE`로 응답합니다.

생성된 메시지 구조체는 복사하면 안 됩니다(`go vet`의 copylocks 경고). 목록 필드는 `[]*pb.RoomInfo`처럼 포인터 슬라이스이고, 구조체는 항상 포인터로 주고받습니다.

`internal/pb` 테스트는 다음을 확인합니다.

- 공식 Python protobuf 런타임이 만든 바이트(골든 벡터)와 인코딩·디코딩 결과가 **양방향으로 일치**하는지. 다른 언어 클라이언트와의 와이어 호환성을 고정합니다.
- 잘린 입력, 잘못된 UTF-8, 필드 번호 0 거절 / 모르는 필드 건너뛰기 / 디코딩 시 이전 값 초기화
- `proto/game.proto`의 enum과 생성 코드가 어긋나면(= `protoc`를 다시 실행하지 않았으면) 실패하는지, 모든 `MsgId`가 `newMessage`에 있는지
- 퍼징(`FuzzUnmarshal`): 임의의 바이트가 어떤 메시지 디코더에서도 패닉을 일으키지 않고, 디코딩된 결과가 다시 인코딩/디코딩해도 같은지

다른 언어 클라이언트(Unity/C#, 웹 등)는 같은 `.proto`로 코드를 생성해 쓰면 됩니다.

## 다음 단계

- 간단한 로직 구현
- 로비 서버가 비정상 종료될 때 남는 참가자 수를 정리하는 방법(인스턴스 하트비트/TTL)
- 상태관리: 유저의 상태가 변하면 해당 내용을 캐시에 저장 (TTL 정책)
- 재접속이 확인되는 경우(세션이 있는 유저의 재접속)시 상태 복구. 복구 위치는 규칙에 따라 변동
- 방 목록 외의 영속 저장(유저 데이터 등), 메트릭(Prometheus), 매치메이킹은 아직 없습니다. 게임 루프 안에서 DB를 직접 호출하지 않고 별도 goroutine/큐로 비동기 저장
- Room에 대한 기준을 정리하고 적당한 규모의 참여자가 들어올 수 있도록 구성
- 패킷에 시퀀스/ACK가 없어서 신뢰성은 TCP에 의존합니다. 위치 데이터는 UDP를 통해 처리

## 테스트

```bash
go test -race ./...
go test -fuzz FuzzUnmarshal ./internal/pb      # 선택: 메시지 디코더 퍼징
go test -fuzz '^FuzzRead$' ./internal/packet   # 선택: 패킷 프레임 퍼징 (FuzzReadSealed, FuzzSealedRoundTrip도 같은 방식)
```

`internal/e2e`는 게이트웨이·로비 서버·게임 서버를 실제로 띄워(로비는 메모리 저장소, Redis는 메모리 구현) 로그인 후 로비 대기, 방 생명주기, 게임 시작(방장 검증·상태 전환·게임 서버 선택·참석자만 입장·미입장 예약 만료·로비 서버 두 대 사이 이동 알림·게임 서버 없음/가득 참/죽은 서버 처리), 대기방 이벤트(입장·퇴장 시 룸 업데이트, 방장 퇴장 시 방 해산, 게임 중 나가기 무시, 로비 서버 두 대 사이 전달), 로비의 DB 반영(생성·인원 변경·비활성화), 로비 서버 2대가 같은 방 목록·정원을 공유하는지, 게임 서버만 죽었을 때 로비 대기자는 유지되는지, 이동 브로드캐스트, 중복 로그인, ID별 라우팅 오류(연결 유지 확인), 인증/로그인·유휴 타임아웃, 패킷 크기 제한, 레이트리밋, 접속자 상한, 쪼개진/붙은 패킷, 게임 서버 다운 시 동작을 검증합니다. 암호화는 중계 프록시로 실제 전송 바이트를 가로채 채팅·방 이름·플레이어 ID가 보이지 않는지, 그리고 변조·재전송·로그인 후 평문 패킷·잘못된 공개키가 모두 거절되는지 확인합니다. `internal/secure`는 HKDF를 RFC 5869 테스트 벡터로 검증합니다.

### 통합 테스트 (로컬 Redis·MySQL)

`internal/e2e/integration_*_test.go`는 `integration` 빌드 태그가 있을 때만 컴파일됩니다. 게이트웨이·로비 서버(2대)·게임 서버(2대)를 프로세스 안에서 띄우되 저장소는 실제 Redis(와 MySQL)를 씁니다. 게임 시작(방장 검증, 상태 2, Redis 유저 위치 `game`/서버 이름, 참석자만 입장), 입장·퇴장 룸 업데이트, 방장 퇴장 시 방 해산, 게임 중 나가기 무시, 접속 종료, 로비 서버 두 대 사이 알림(Redis inbox), 방 수가 가장 적은 게임 서버 선택, 게임 서버 없음을 확인하고 각 단계의 DB 행(`status`, `participants`)과 Redis 키를 직접 조회합니다.

```bash
# 1) 로컬 Redis (기본 127.0.0.1:6379, DB 15)
go test -tags integration -race ./internal/e2e -run Integration -v

# 2) Redis + MySQL (db/schema.sql 적용, 드라이버: go get github.com/go-sql-driver/mysql)
GOSOCKET_TEST_DSN='user:pass@tcp(127.0.0.1:4406)/go_socket' \
  go test -tags 'integration mysql' -race ./internal/e2e -run Integration -v
```

| 환경 변수 | 의미 |
|---|---|
| `GOSOCKET_TEST_REDIS` | Redis 주소, 기본 `127.0.0.1:6379` |
| `GOSOCKET_TEST_REDIS_DB` | Redis DB 번호, 기본 `15` |
| `GOSOCKET_TEST_REDIS_PASSWORD` | Redis 비밀번호(선택) |
| `GOSOCKET_TEST_DSN` | MySQL DSN (`mysql` 태그일 때 필수, 없으면 skip) |

`mysql` 태그 없이 실행하면 방 테이블만 메모리 구현입니다. 서버 이름과 플레이어 ID는 실행마다 고유하게 만들고, 끝나면 자기가 만든 Redis 키(유저 위치, 방 멤버, inbox, 게임 서버 등록)를 지웁니다. 방 행은 MySQL에 비활성(status 0)으로 남습니다. 로비가 다른 게임 서버를 고르지 않도록 해당 Redis DB에 게임 서버가 이미 등록되어 있으면 테스트를 건너뜁니다. 실행 중인 개발 서버가 쓰는 DB와 다른 번호를 쓰세요.

```bash
go test -bench . ./internal/secure     # 암호화 비용 측정

# 실제 MySQL로 store 확인 (db/schema.sql 적용 + 드라이버 설치 후)
GOSOCKET_TEST_DSN='user:pass@tcp(127.0.0.1:4406)/go_socket' go test -tags mysql ./internal/store
```

주의: 이 통합 테스트는 자기가 만든 방만 다루지만, 테스트 행이 비활성 상태로 남습니다. 테스트용 DB에서만 실행하세요.
