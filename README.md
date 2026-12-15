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

로그인한 클라이언트는 먼저 **로비 서버**에서 대기합니다(`WELCOME_RES`는 로비가 보냅니다). 방을 만들거나 참가하면 **대기방**에 자리가 잡히고(`JOINED_RES`), 방을 만든 사람이 `START_GAME_REQ`를 보내면 로비가 게임 서버를 골라 방을 만들게 하고 참가자를 그리로 보냅니다. 게임 방에 들어가면 게이트웨이가 그 세션을 **게임 서버**에 붙이고 이후 방 메시지(1100–1999)를 게임 서버로 보냅니다. `LEAVE_ROOM_REQ`나 접속 종료로 나가면 다시 로비로 돌아옵니다. 자세한 순서는 아래 "게임 시작" 절에 있습니다.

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
  iam/             IAM(kotlin-iam) HTTP 클라이언트 (내 정보, 서비스 접근 확인, 사용 시간 차감·환급)
  gateway/         TCP 세션, 인증(Authenticator, IAM 로그인), 게이트웨이 라우터, 로비 링크 재연결, Redis로 찾는 게임 서버 링크
  lobby/           로비 서버: 세션 대기, 방 목록/생성/참가/퇴장, 대기방 업데이트, 게임 시작, 방 상태를 store에 비동기 저장
  gamehost/        모든 게임 서버의 공통부: 링크 수신, 방 생성 요청, 참석자 예약·입장 검증, 방 goroutine, Redis 등록. 게임은 Game/RoomLogic 인터페이스로 꽂음
games/             게임별 로직 (한 게임 = 패키지 하나)
  sandbox/         첫 게임이자 참고용 (README.md)
  sanctum/         N x N 칸 위의 턴제 대전 (README.md)
  games.go         서버가 실행할 수 있는 게임 목록 (-game 으로 선택)
  store/           room 저장소(MySQL / 메모리), DB 작업 Worker
  e2e/             게이트웨이 + 로비 서버 + 게임 서버를 프로세스 내에서 띄우는 테스트 (integration 태그: 실제 Redis·MySQL)
db/schema.sql      room 테이블 생성 스크립트
db/sanctum.sql     sanctum 테이블 생성 스크립트 (games/sanctum/README.md)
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

## 게임 구조와 새 게임 추가

게임 서버는 게임과 무관한 공통부(`internal/gamehost`)와 게임별 로직(`games/<이름>`)으로 나뉩니다.

| 공통부(gamehost)가 하는 일 | 게임이 하는 일 |
|---|---|
| 게이트웨이·로비 서버 링크, 방 생성 요청 처리, 참석자 예약과 만료 | 방 안의 규칙과 상태 |
| 입장 검증(참석자만), 입장 완료 패킷(`ENTER_GAME_RES`) 전송 | 입장 시 초기 상태 (`OnJoin`에서 응답에 필드를 추가할 수 있음) |
| 방당 goroutine과 inbox, 틱 호출, 방 수 Redis 게시, 등록 | 메시지 처리(`OnMessage`), 틱 처리(`Tick`) |
| 게임 이름을 Redis 서버 정보에 등록 | 이름(`Game.Name`)과 방 로직 생성(`Game.NewRoom`) |
| 방 종료(`RoomEnv.End`)와 강퇴(`RoomEnv.Eject`): 클라이언트에 `MOVE_TO_LOBBY_NOTI`, Redis 위치를 로비로, 로비 서버에 방 해제 알림, 방 닫기 | 언제 끝낼지, 누구를 내보낼지 |
| 방이 닫힐 때 `Config.OnRoomClose` 호출(방 테이블 정리에 사용) | 방 종료 시 정리(선택: `Closer`), 인원 상한(선택: `Capped`) |
| 다른 goroutine에서 방으로 되돌아오는 길(`RoomEnv.Post`) | DB 같은 느린 작업을 방 밖에서 하고 결과를 `Post`로 받기 |

```go
type Game interface {
    Name() string
    NewRoom(env *gamehost.RoomEnv) gamehost.RoomLogic
}
type RoomLogic interface {
    OnJoin(p *gamehost.Session, res *pb.JoinedRes)
    OnLeave(p *gamehost.Session)
    OnMessage(p *gamehost.Session, msgID uint16, payload []byte) error
    Tick(now time.Time)
}
```

새 게임을 만드는 순서:

1. `games/<이름>/` 패키지를 만들고 `Game`과 `RoomLogic`을 구현합니다(`games/sandbox`가 참고용입니다). 메시지 핸들러는 `router`로 등록하면 됩니다.
2. 메시지 ID는 `internal/pb`에 정해 둔 게임별 대역(100개)을 씁니다.
3. `games/games.go`의 목록에 한 줄을 추가합니다.
4. `go run ./cmd/gameserver -game <이름>`으로 실행하고, 그 게임의 로비는 `go run ./cmd/lobbyserver -game <이름>`으로 띄웁니다. 로비는 자기 게임을 실행하는 게임 서버에만 방 생성을 요청합니다(`-game`을 주지 않으면 모든 게임 서버가 대상입니다).

여러 게임을 운영할 때는 게임마다 로비(와 방 테이블)를 따로 둡니다. 방 테이블에 게임 종류 컬럼이 없기 때문입니다.

## 게임

| 게임 | 설명 | 문서 |
|---|---|---|
| sandbox | 필드 위를 이동하고 채팅하는 참고용 게임 | [games/sandbox/README.md](games/sandbox/README.md) |
| sanctum | N x N 칸 위에서 2~6명이 턴제로 싸우는 게임 | [games/sanctum/README.md](games/sanctum/README.md) |

게임별 규칙, 메시지, 저장 데이터, 실행 옵션은 각 게임 폴더의 README에 있습니다. 서버를 띄울 때는 `-game <이름>`으로 게임을 고릅니다(아래 "실행").

## 로비 서버와 MySQL

로비 서버는 **여러 대**를 띄울 수 있으므로 방 목록의 기준은 MySQL이고, 로비 서버는 방 정보를 메모리에 두지 않습니다. 정합성이 필요한 변경은 전부 **한 번의 원자적 동작**입니다.

| 동작 | 내용 |
|---|---|
| 방 목록 | 활성(status 1)인 방을 ID 순으로 조회합니다(기본 100개). |
| 방 생성 | 참가자 1명, 활성 상태로 행을 추가합니다. **방 ID는 `room.id`(AUTO_INCREMENT)** 이고, 추가가 끝나야 방이 생깁니다. |
| 방 참가 | 활성 상태이고 정원에 여유가 있을 때만 참가자 수를 1 늘립니다. 조건 확인과 증가가 한 번에 일어나서 마지막 자리를 두 로비가 동시에 차지하지 못합니다. 게임이 시작된 방(status 2)은 `ERR_GAME_STARTED`입니다. |
| 게임 시작 | 활성 상태이고 방을 만든 사람일 때만 status를 2로 바꿉니다. 확인과 변경이 한 번에 일어나서 로비가 여러 대여도 한 번만 성공하고, 실패하면 이유(없는 방 / 방장 아님 / 이미 시작)를 구분해 돌려줍니다. |
| 시작 취소 | 게임 서버를 못 찾으면 status 2를 다시 1로 되돌립니다(이미 비활성이 된 방은 그대로). |
| 퇴장 (대기방) | 활성 상태일 때만 참가자 수를 1 줄이고, 마지막 사람이면 같은 동작에서 status를 0으로 바꿉니다(행은 지우지 않음). 게임 중(status 2)이면 아무것도 바꾸지 않고 에러도 보내지 않습니다(무시). |
| 방장 퇴장 (대기방) | 활성 상태일 때만 status를 0, 참가자 수를 0으로 바꿉니다. 게임 중이면 무시합니다. |
| 접속 종료 | 대기방이면 위와 같고(방장이면 방 해산), 게임 중인 방이면 참가자 수만 1 줄입니다. |

모든 변경은 조건 확인과 변경이 한 번에 일어나는 원자적 동작이라, 로비 서버가 여러 대여도 같은 규칙이 적용됩니다. 구체적인 쿼리는 `internal/store/mysql.go`에 있습니다.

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

테이블 정의는 `db/schema.sql`에 있습니다(컬럼의 의미는 그 파일의 주석 참고). 테이블이 늘어나도 README에는 SQL을 옮겨 적지 않습니다.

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
GAME_SERVER_NAME=game-1 GAME_SERVER_IP=10.0.0.5 REDIS_ADDR=127.0.0.1:6379 go run ./cmd/gameserver -game sandbox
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
| 방 상태가 2(게임 중)일 때 `LEAVE_ROOM_REQ` | 무시합니다(응답·상태 변경 없음). 방장도 같습니다. 상태 확인은 DB의 조건부 갱신이 하므로 로비 서버가 여러 대여도 같습니다. |

`ROOM_UPDATE_NOTI` 본문은 `RoomInfo`라서 인원 수만 있고 멤버 목록은 없습니다.

## 실행

```bash
go run ./cmd/lobbyserver -listen :9100 -dsn 'user:pass@tcp(127.0.0.1:4406)/go_socket' -debug   # 터미널 1: 로비 서버
go run ./cmd/gameserver -listen :9000 -debug                                                  # 터미널 2: 게임 서버 (기본 게임: sandbox)
go run ./cmd/gateway -listen :7000 -lobby 127.0.0.1:9100 -dev -debug                           # 터미널 3: 게이트웨이 (-dev: 개발용 인증)
go run ./cmd/testclient -addr 127.0.0.1:7000 -player alice                                    # 터미널 4
go run ./cmd/testclient -addr 127.0.0.1:7000 -player bob                                      # 터미널 5
```

서버 설정은 실행 인자 또는 환경변수로 줍니다. 쓸 수 있는 환경변수는 `.env.example`에 모아 두었습니다(`cp .env.example .env`로 복사해 필요한 줄의 주석을 풉니다. `.env`는 git에 올리지 않습니다). 모두 선택이며 비우면 메모리 저장소로 동작합니다.

게임을 sandbox 말고 다른 것으로 실행하려면 게임 서버와 로비를 모두 같은 게임으로 띄웁니다(`-game <이름>`). 게임별 옵션과 실행 예는 그 게임 폴더의 README를 보세요(예: [sanctum](games/sanctum/README.md)).

게임 서버는 Redis로 찾기 때문에 **세 프로세스 모두 같은 Redis를 가리켜야** 합니다(`REDIS_ADDR` 또는 `-redis`). 게임 서버를 여러 대 띄울 때는 `GAME_SERVER_NAME`을 서버마다 다르게 주세요.

로비 서버를 여러 대 띄우려면 같은 `-dsn`으로 포트만 달리 실행하고(게이트웨이마다 `-lobby`로 하나씩 지정), 로비 서버가 죽으면 그 로비에 붙은 게이트웨이는 모든 접속을 끊고 새 접속을 거절합니다. 게임 서버가 죽으면 **그 서버의 게임에 들어가 있던 클라이언트만** 끊기고, 로비에서 대기 중인 클라이언트는 유지됩니다(그 서버가 등록에서 빠지면 게임 시작은 다른 서버로 갑니다. 서버가 없으면 `ERR_NO_GAME_SERVER`).

테스트 클라이언트는 접속 즉시 `LoginReq`를 보내고 15초마다 하트비트를 보냅니다. 명령: `rooms`, `create [이름] [최대인원]`, `join <room_id>`, `start`(방장), `enter`(이동 알림을 받은 뒤), `leave`, `move <dx> <dy>`, `chat <text>`, sanctum용 `sstart`(방장이 게임 시작), `place <x> <y>`(시작 칸), `act <x> <y> <스킬 1~3> [tx ty]`(x y로 이동하고 스킬 사용, 3은 대상 칸 필요), `sleave`(로비로), `hb`, `raw <id> [hex]`, `quit`. 받은 패킷은 `<- JOINED_RES {...}`처럼 메시지 이름과 JSON으로 출력됩니다(`-quiet`: 상태/하트비트 숨김).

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
| 1100–1999 | 방 | 게임의 `RoomLogic.OnMessage` (게이트웨이가 게임 서버로 보내고, 게임 서버가 플레이어의 방으로 전달). 게임마다 100개씩: 1100–1199 sandbox, 1200–1299 sanctum, 다음 게임은 그다음 100개 |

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

## 브라우저 연결 (WebSocket)

브라우저는 TCP 소켓을 열 수 없으므로 게이트웨이가 WebSocket으로도 연결을 받습니다. `-ws-listen :7001`(또는 `GATEWAY_WS_LISTEN`)을 주면 TCP(`-listen`)와 함께 WebSocket 수신부가 열리고, 핸드셰이크 경로는 `/ws`입니다. 연결된 뒤에는 TCP와 같은 패킷(길이 u32 + msg_id u16 + protobuf, 로그인 뒤에는 AES-GCM 암호화)을 그대로 주고받으므로 로그인, 키 교환, IAM 토큰 갱신, 로비, 게임 입장 흐름이 TCP 클라이언트와 같습니다.

- **프레이밍**: 바이너리 메시지만 씁니다(텍스트 메시지는 연결을 끊습니다). 서버에서 클라이언트로 가는 메시지는 패킷 경계와 맞지 않을 수 있습니다. 한 메시지에 패킷 여러 개가 들어 있거나 한 패킷이 여러 메시지에 나뉘어 올 수 있으므로, 브라우저 클라이언트는 받은 바이트를 이어 붙인 뒤 길이 접두로 패킷을 잘라야 합니다. 클라이언트가 보낼 때는 패킷 하나를 메시지 하나로 보내면 됩니다.
- **암호화**: 로그인 뒤의 패킷 암호화(X25519 + AES-GCM)는 WebSocket 위에서도 그대로 씁니다. 브라우저에서는 Web Crypto의 X25519를 지원하는 환경이거나 JS 라이브러리가 필요합니다. 운영에서는 이와 별개로 `wss`(TLS)를 쓰세요.
- **TLS(wss)**: 로드 밸런서가 TLS를 끝내면 게이트웨이는 평문 WebSocket으로 받으면 됩니다. 게이트웨이가 직접 TLS를 끝내려면 `-ws-cert`, `-ws-key`를 줍니다. 페이지가 https이면 브라우저는 `wss`만 허용합니다.
- **허용 출처**: 브라우저가 보내는 `Origin`을 확인합니다. `-ws-origins https://game.example.com,...`(또는 `GATEWAY_WS_ORIGINS`)에 적은 출처만 허용하고, 비워 두면 게이트웨이와 같은 호스트에서 서비스한 페이지만 허용합니다. `*`는 모든 출처를 허용하므로 개발에서만 쓰세요. `Origin`이 없는 요청(브라우저가 아닌 클라이언트)은 통과하며, 인증은 로그인 패킷의 토큰이 맡습니다.
- **연결 수·시간 제한**: TCP와 같은 `MaxClients`, 로그인 제한 시간, 유휴 시간, 요청 속도 제한이 적용됩니다.
- 테스트 클라이언트는 `-ws`를 주면 WebSocket으로 접속합니다: `go run ./cmd/testclient -ws -addr 127.0.0.1:7001 -player alice`.
- 브라우저가 IAM(로그인, 토큰 갱신)에 직접 요청하는 경우에는 IAM 쪽 CORS 허용이 필요합니다(IAM README의 `iam.cors.allowed-origins`).

## IAM 연동

게임은 IAM(kotlin-iam)의 서비스 하나(`GAME`)입니다. 게이트웨이를 `-iam-url`로 띄우면 클라이언트는 IAM에 로그인해 받은 access token으로 게임에 로그인합니다.

```
클라이언트 ── IAM 로그인 ──▶ IAM                     access token 발급
클라이언트 ── LOGIN_REQ{token, client_pub, org_id} ──▶ 게이트웨이
                 게이트웨이 ── GET /api/auth/me ──────────▶ IAM  토큰 검증 + 계정 조회
                 게이트웨이 ── GET /api/usage/services/GAME/access ─▶ IAM  플랜·권한·좌석 확인
                 IAM 계정(UUID) → 숫자 플레이어 ID (iam_user 테이블)
클라이언트 ── ENTER_GAME_REQ ──▶ 게이트웨이 ── POST /api/usage/services/GAME ─▶ IAM  사용 시간 차감
                                  차감되면 게임 서버로 입장, 쿼터가 부족하면 ERR_QUOTA_EXCEEDED + 대기 시간
```

- **로그인 검증**: 토큰은 IAM이 매번 DB로 확인하므로(서명·만료·발급자, 활성 계정, 이메일 인증, 전체 로그아웃·비밀번호 재설정 이후 발급 여부) 로그아웃이나 비활성화가 바로 반영됩니다. IAM이 접근 확인에서 서비스 사용 자격이 없다고 하면(`no_seat`, `service_not_granted`, `service_not_in_plan` 등) `ERR_SERVICE_DENIED`로 로그인을 거절합니다. 쿼터가 소진된 상태(`quota_exhausted`)는 로그인은 되고 게임 입장만 막힙니다. 여러 조직에 속한 계정은 `LOGIN_REQ.org_id`로 조직을 지정해야 입장 때 차감할 수 있습니다.
- **플레이어 ID**: IAM 계정 ID는 UUID이고 게임의 방·캐릭터는 숫자 ID를 쓰므로, 처음 로그인하는 계정에 다음 번호를 주고 이후 같은 번호를 씁니다(`iam_user` 테이블, `-dsn`/`GAME_DSN`의 MySQL). `-dsn`이 없으면 메모리에 두며 재시작하면 번호가 바뀌므로 로컬 확인용입니다. 번호로 IAM 계정을 되찾는 조회는 `store.Users.Lookup`입니다.
- **토큰 갱신**: access token은 수명이 짧습니다. 클라이언트가 IAM에서 새 토큰을 받을 때마다 `TOKEN_UPDATE_REQ{token}`을 보내면 게이트웨이가 같은 계정의 토큰인지 확인하고 바꿉니다(응답은 `USER_INFO_RES`). 다른 계정의 토큰이면 연결을 끊습니다. 토큰이 만료된 채로 `USER_INFO_REQ`나 입장을 요청하면 `ERR_UNAUTHORIZED`("TOKEN_UPDATE_REQ로 새 토큰을 보내라")로 답하고 연결은 유지합니다.
- **유저 정보 조회**: `USER_INFO_REQ`(본문 없음)는 IAM 계정 ID, 플레이어 ID, 이메일, 지금 서비스를 쓸 수 있는지(`allowed`, 안 되면 `reason`), 남은 1시간·1일 쿼터(초, -1은 제한 없음)를 `USER_INFO_RES`로 돌려줍니다. 매번 IAM에 물어보며, 한 연결은 1초에 한 번만 물을 수 있습니다(`ERR_RATE_LIMITED`).
- **게임으로 이어지는 요청마다 사전 확인**(IAM의 답은 한 연결에서 `QuotaCacheTTL`(기본 3초) 동안 재사용하므로, 같은 요청을 연달아 보내도 IAM 호출은 그 시간에 한 번입니다. 토큰이 만료됐거나 IAM에 닿지 못한 실패는 재사용하지 않습니다): 방 만들기(`CREATE_ROOM_REQ`), 방 들어가기(`JOIN_ROOM_REQ`), 게임 시작(`START_GAME_REQ`)을 로비로 넘기기 전에 게이트웨이가 플레이어 본인의 토큰으로 IAM에 "게임 1회 비용(`-iam-usage-seconds`)만큼 지금 쓸 수 있는가"를 묻습니다(차감은 하지 않음). 쿼터가 모자라면 요청은 로비에 가지 않고 `ERR_QUOTA_EXCEEDED`와 `retry_after_seconds`로, 플랜·권한 문제면 `ERR_SERVICE_DENIED`로 거절합니다. 그래서 쿼터가 모자란 플레이어는 방을 만들거나 들어갈 수 없고 로비 조회만 합니다. 방장의 시작 요청에서도 확인하므로 쿼터가 중간에 소진돼도 게임이 시작되지 않습니다. 토큰이 만료됐으면 `ERR_UNAUTHORIZED`, IAM에 닿지 못하면 서버 불가 오류를 돌려주며 요청은 로비로 넘기지 않습니다. 이 확인은 요청마다 IAM을 호출하므로 방 목록 조회 같은 다른 요청에는 하지 않습니다.
- **입장 시 차감**: 차감은 로그인이 아니라 게임 서버로 옮겨 가는(룸에 입장하는) `ENTER_GAME_REQ` 때 합니다. 게임 서버에 붙이기 전에 `-iam-usage-seconds`(기본 180초)만큼 플레이어 본인의 토큰으로 차감하고, 로그인과 로비·대기방 이용에는 차감이 없습니다.
  - 플랜에 게임이 없거나 쿼터가 모자라면 입장하지 않고 로비로 돌려보냅니다. 쿼터 부족은 `ERR_QUOTA_EXCEEDED`와 `retry_after_seconds`(다시 쓸 수 있을 때까지 남은 초)로, 그 밖의 거절은 `ERR_SERVICE_DENIED`(메시지에 IAM 사유)로 알린 뒤 `LEFT_RES`가 따라옵니다. 이 플레이어는 로비에만 있을 수 있고, 쿼터가 풀린 뒤 새 게임으로 입장하면 됩니다.
  - 토큰이 만료됐거나 IAM에 닿지 못한 경우는 로비로 보내지 않고 오류만 알립니다. 새 토큰을 보내거나 잠시 뒤 `ENTER_GAME_REQ`를 다시 보내면 됩니다.
  - 이미 차감한 같은 룸으로 다시 들어오면(연결이 끊겨 다시 로그인한 경우 포함) 차감하지 않습니다. 차감한 룸 ID는 Redis의 사용자 항목(`paid`)에 기록하고, 게임 중인 사용자가 다시 로그인해도 게임 위치(`type`, `server`, `room`)는 유지합니다. 로비로 돌아가면 이 기록은 지워집니다.
  - 차감 뒤 게이트웨이가 게임 서버에 붙이지 못한 경우에는 환급합니다.
  - 게임 서버가 입장을 거절하거나(예약이 없거나 늦게 들어온 경우), 게임이 시작되기 전에 끝나서(인원 부족 등) 플레이어가 아무것도 얻지 못한 경우에도 환급합니다. 게임 서버가 로비로 돌려보내는 메시지(링크의 `KindLeave`)에 "제공하지 못함" 표시(`link.LeaveUnserved`)를 붙이면 게이트웨이가 그 차감을 IAM에 환급 요청합니다. 게임을 실제로 진행한 뒤의 퇴장이나 종료는 환급하지 않습니다. 게임 코드는 `RoomEnv.EjectUnserved`, `RoomEnv.EndUnserved`로 이를 표시합니다.
- **설정**: `-iam-url`(`IAM_URL`), `-iam-service`(`IAM_SERVICE`, 기본 `GAME`), `-iam-usage-seconds`(기본 180, 0이면 차감 안 함), `-dsn`(`GAME_DSN`). IAM에는 서비스 `GAME`을 등록하고 플랜에 쿼터를 넣어야 합니다(IAM의 README 참고).
- 테스트 클라이언트: `-iam-token <토큰> [-org <조직 ID>]`로 로그인하고 `me`(내 정보), `token <새 토큰>` 명령을 씁니다.

## 인증

게이트웨이는 인증 설정이 없으면 시작하지 않습니다. 클라이언트는 연결 후 **첫 메시지로 `LoginReq`**를 보내야 하고(기본 10초 이내), 그 전의 다른 메시지는 `NOT_LOGGED_IN`으로 연결이 종료됩니다.

- `-dev`: `LoginReq.token`을 플레이어 ID로 그대로 신뢰합니다. **로컬 개발 전용**입니다.
- `-ws-listen <주소>`, `-ws-origins <출처,...>`, `-ws-cert`, `-ws-key`: 브라우저용 WebSocket 수신부입니다. 위의 "브라우저 연결" 참고.
- `-secret <값>` (또는 `GATEWAY_SECRET`): HMAC-SHA256 서명 토큰을 검증합니다. 형식은 `<playerID>.<만료unix>.<hex 서명>`이고 로그인 서버에서 `gateway.HMACAuth.Issue`로 발급합니다. 테스트 클라이언트는 `-secret`을 주면 토큰을 직접 서명해 보냅니다.
- `-iam-url <주소>` (또는 `IAM_URL`): **IAM 로그인**입니다. 아래 "IAM 연동" 참고.
- 다른 방식은 `gateway.Authenticator` 인터페이스(`Authenticate(token string) (playerID, error)`)만 구현하면 됩니다.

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

## 테스트

```bash
go test -race ./...
go test -fuzz FuzzUnmarshal ./internal/pb      # 선택: 메시지 디코더 퍼징
go test -fuzz '^FuzzRead$' ./internal/packet   # 선택: 패킷 프레임 퍼징 (FuzzReadSealed, FuzzSealedRoundTrip도 같은 방식)
```

`internal/gamehost`는 가짜 게임으로 호스트가 방 로직을 호출하는 방식(입장 응답에 게임이 값을 추가, 메시지 대역, 다른 게임 방 요청 거절, 서버마다 자기 게임 실행, 방 종료·강퇴·인원 상한·방 닫힘 훅)을 검증하고, `games/sanctum`은 맵 생성(연결성·해시·저장 데이터 복원)·이동 규칙·스킬 범위·크리티컬 확률을 단위 테스트로, 실제 게임 서버를 띄워 대기·시작·배치·턴·시간 초과·성소·사망·퇴장·보상·맵 중복 저장·저장소 실패·로그를 검증하고, `internal/e2e`는 게이트웨이·로비 서버·게임 서버를 실제로 띄워(로비는 메모리 저장소, Redis는 메모리 구현) 로그인 후 로비 대기, 방 생명주기, 게임 시작(방장 검증·상태 전환·게임 서버 선택·참석자만 입장·미입장 예약 만료·로비 서버 두 대 사이 이동 알림·게임 서버 없음/가득 참/죽은 서버 처리·로비가 자기 게임의 게임 서버만 고르는지), 대기방 이벤트(입장·퇴장 시 룸 업데이트, 방장 퇴장 시 방 해산, 게임 중 나가기 무시, 로비 서버 두 대 사이 전달), 로비의 DB 반영(생성·인원 변경·비활성화), 로비 서버 2대가 같은 방 목록·정원을 공유하는지, 게임 서버만 죽었을 때 로비 대기자는 유지되는지, 이동 브로드캐스트, 중복 로그인, ID별 라우팅 오류(연결 유지 확인), 인증/로그인·유휴 타임아웃, 패킷 크기 제한, 레이트리밋, 접속자 상한, 쪼개진/붙은 패킷, 게임 서버 다운 시 동작을 검증합니다. 암호화는 중계 프록시로 실제 전송 바이트를 가로채 채팅·방 이름·플레이어 ID가 보이지 않는지, 그리고 변조·재전송·로그인 후 평문 패킷·잘못된 공개키가 모두 거절되는지 확인합니다. `internal/secure`는 HKDF를 RFC 5869 테스트 벡터로 검증합니다. `internal/iam`은 가짜 HTTP 서버로 IAM 응답(401·429·422 등) 해석을, `internal/e2e/iam_test.go`는 IAM 모양의 가짜 서버를 붙인 게이트웨이로 IAM 로그인(계정 번호 유지, 거절 사유), 내 정보 조회·토큰 갱신, 입장 시 차감과 쿼터 초과 응답을 검증합니다.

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

게임별 테스트(규칙 단위 테스트, MySQL 저장소 테스트)는 각 게임 폴더의 README를 보세요. `internal/store`의 MySQL 테스트는 `db/schema.sql`을 적용한 DB에서 `GOSOCKET_TEST_DSN='...' go test -tags mysql ./internal/store`로 확인합니다. `internal/e2e`에는 게임 한 판을 로비에서 시작해 게이트웨이·게임 서버를 거쳐 로비로 돌아오기까지 전체 경로로 확인하는 테스트도 있습니다.

`mysql` 태그 없이 실행하면 방 테이블만 메모리 구현입니다. 서버 이름과 플레이어 ID는 실행마다 고유하게 만들고, 끝나면 자기가 만든 Redis 키(유저 위치, 방 멤버, inbox, 게임 서버 등록)를 지웁니다. 방 행은 MySQL에 비활성(status 0)으로 남습니다. 로비가 다른 게임 서버를 고르지 않도록 해당 Redis DB에 게임 서버가 이미 등록되어 있으면 테스트를 건너뜁니다. 실행 중인 개발 서버가 쓰는 DB와 다른 번호를 쓰세요.

```bash
go test -bench . ./internal/secure     # 암호화 비용 측정

# 실제 MySQL로 store 확인 (db/schema.sql 적용 + 드라이버 설치 후)
GOSOCKET_TEST_DSN='user:pass@tcp(127.0.0.1:4406)/go_socket' go test -tags mysql ./internal/store
```

주의: 이 통합 테스트는 자기가 만든 방만 다루지만, 테스트 행이 비활성 상태로 남습니다. 테스트용 DB에서만 실행하세요.
