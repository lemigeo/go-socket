# go-socket

Go로 만든 소켓 게임 서버의 기본 골격입니다. 클라이언트 접속을 받는 **게이트웨이**와 게임 로직을 돌리는 **게임 서버**가 분리되어 있고, 클라이언트와는 **TCP + Protobuf**로 통신하며 **메시지 ID로 핸들러를 찾아 호출**합니다. 외부 의존성은 공식 protobuf 라이브러리(`google.golang.org/protobuf`) 하나입니다.

```
[클라이언트] ──TCP(길이 프레임 + protobuf, 로그인 후 AES-GCM)──▶ [Gateway] ──TCP(링크 프레임, 1개 연결)──▶ [Game Server]
                                              로그인·하트비트·                           Lobby ─ Room(방당 goroutine 1개)
                                              레이트리밋·중계                            틱 시뮬레이션·브로드캐스트
```

## 구조

```
proto/game.proto   클라이언트 ↔ 서버 메시지 계약(메시지 ID enum 포함)
cmd/
  gateway/         게이트웨이 실행 파일
  gameserver/      게임 서버 실행 파일
  testclient/      터미널용 TCP+protobuf 테스트 클라이언트
internal/
  pb/              protoc가 생성한 메시지 타입(game.pb.go) + 메시지 ID 상수/레지스트리(pb.go)
  packet/          클라이언트 TCP 프레임 읽기/쓰기(평문 + 암호화)
  secure/          키 교환(X25519), 키 파생(HKDF), 패킷 암호화(AES-GCM)
  router/          메시지 ID → 핸들러 라우터(제네릭, 미들웨어, fallback)
  link/            게이트웨이 ↔ 게임 서버 프레임, 비동기 전송 큐
  gateway/         TCP 세션, 인증(Authenticator), 게이트웨이 라우터, 링크 재연결
  game/            Lobby(세션·방 목록), Room(게임 인스턴스), 각자의 라우터
  e2e/             게이트웨이 + 게임 서버를 프로세스 내에서 띄우는 통합 테스트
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

## 실행

```bash
go run ./cmd/gameserver -listen :9000 -debug                              # 터미널 1: 게임 서버
go run ./cmd/gateway -listen :7000 -backend 127.0.0.1:9000 -dev -debug    # 터미널 2: 게이트웨이 (-dev: 개발용 인증)
go run ./cmd/testclient -addr 127.0.0.1:7000 -player alice                # 터미널 3
go run ./cmd/testclient -addr 127.0.0.1:7000 -player bob                  # 터미널 4
```

테스트 클라이언트는 접속 즉시 `LoginReq`를 보내고 15초마다 하트비트를 보냅니다. 명령: `rooms`, `create [이름] [최대인원]`, `join <room_id>`, `leave`, `move <dx> <dy>`, `chat <text>`, `hb`, `raw <id> [hex]`, `quit`. 받은 패킷은 `<- JOINED_RES {...}`처럼 메시지 이름과 JSON으로 출력됩니다(`-quiet`: 상태/하트비트 숨김).

```
alice> create arena 4          # 방 생성 후 자동 입장
bob>   rooms
bob>   join r1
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

게이트웨이 ↔ 게임 서버 링크: `| length u32 | kind u8 | session u64 | msg_id u16 | payload |` (`kind`: Connect / Disconnect / Data). 게이트웨이는 게임 메시지를 해석하지 않고 `msg_id`와 payload를 그대로 전달합니다.

## 메시지 ID와 핸들러

ID 대역으로 담당 계층이 정해집니다.

| 대역 | 담당 | 라우터 |
|---|---|---|
| 1–999 | 게이트웨이 | `gateway.Server.routes` |
| 1000–1099 | 로비 | `game.Lobby.routes` |
| 1100–1199 | 방 | `game.Room.routes` (로비가 플레이어의 방으로 전달) |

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
- **범위**: 암호화는 클라이언트 ↔ 게이트웨이 구간입니다. 게이트웨이가 복호화해서 게임 서버로 평문 전달하므로 게이트웨이 ↔ 게임 서버 링크는 같은 사설망 안이라는 전제입니다. 다른 네트워크를 지나면 그 구간도 TLS나 VPN이 필요합니다.

**이 방식이 막지 못하는 것**
1. **능동적 중간자 공격(MITM)**: 서버를 인증하지 않는 키 교환이라서, 통신 내용을 읽는 것(도청)은 막아도 중간에서 패킷을 바꿔치기하는 공격자가 양쪽과 각각 키를 교환하면 뚫립니다. 막으려면 클라이언트 앱에 서버의 고정 공개키(또는 인증서)를 내장해 서버를 검증해야 합니다.
2. **평문 토큰**: 위 인증 항목 참고.
3. **키 교체 없음**: 키는 연결 수명 동안 유지됩니다. 카운터는 2^64까지 쓸 수 있어서 소진될 일은 없습니다.

위 1, 2번은 이 모듈 안에서 풀기 어려우므로 **게이트웨이 앞단에 SSL(TLS) 서버를 두어서 해결해야 합니다.** 아래 "SSL 서버를 앞단에 두기"를 보세요.

### SSL 서버를 앞단에 두기

실서비스에서는 클라이언트가 게이트웨이에 직접 접속하지 않고, **TLS를 종료하는 SSL 서버(L4 로드밸런서, 리버스 프록시)를 게이트웨이 앞에 두는 구성**을 전제로 합니다.

```
[클라이언트] ──TLS──▶ [SSL 서버 / L4 LB] ──TCP(사설망)──▶ [Gateway] ──TCP(사설망)──▶ [Game Server]
             인증서 검증·암호화          TLS 종료·헬스체크       인증·라우팅·레이트리밋
```

| 문제 | 앞단 TLS로 해결되는지 |
|---|---|
| 서버 미인증(능동적 MITM) | 해결. 클라이언트가 LB의 서버 인증서를 검증합니다. 모바일 앱은 인증서/공개키 핀닝을 더하면 더 안전합니다. |
| 평문 토큰 | 해결. `LoginReq`가 TLS 안에서 전달됩니다. |
| 키 교체 없음 | 부분적으로 완화. TLS 1.3은 키 갱신(KeyUpdate)을 지원하지만 LB가 자동으로 수행한다는 보장은 없습니다. 연결 수명을 너무 길게 두지 않는 것이 현실적인 대응입니다. |

적용할 때 지켜야 할 것:

- **L4(TCP) 모드여야 합니다.** 이 프로토콜은 HTTP가 아니므로 HTTP 전용 LB(예: AWS ALB)로는 중계할 수 없습니다. TLS 리스너를 지원하는 TCP 로드밸런서(AWS NLB, GCP SSL 프록시 LB, nginx `stream` 모듈 등)를 사용하세요.
- **게이트웨이는 사설망에만 노출합니다.** LB와 게이트웨이 사이는 평문이므로 게이트웨이 포트는 보안 그룹/방화벽으로 LB에서 오는 트래픽만 허용하고, 인터넷에 직접 열지 않습니다. 게이트웨이를 직접 노출하면 이 문서의 "막지 못하는 것"이 그대로 남습니다.
- **TLS 1.2 이상**만 허용하고, 인증서 갱신은 LB 쪽에서 자동화합니다.
- **클라이언트 IP**: LB 뒤에서는 게이트웨이가 LB 주소를 봅니다. IP 기준 제한이나 차단이 필요하면 LB의 PROXY protocol을 켜고 게이트웨이에서 읽도록 추가해야 합니다(현재는 로그에만 쓰므로 미구현).
- **타임아웃**: LB의 유휴 타임아웃이 게이트웨이의 유휴 타임아웃(기본 60초)이나 클라이언트 하트비트 주기(권장 15초)보다 길어야 합니다. 배포 시에는 LB의 연결 드레이닝을 켜 두세요.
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
- 상태관리: 유저의 상태가 변하면 해당 내용을 캐시에 저장 (TTL 정책)
- 재접속이 확인되는 경우(세션이 있는 유저의 재접속)시 상태 복구. 복구 위치는 규칙에 따라 변동
- 게이트웨이 1대 ↔ 게임 서버 1대 구조, N:N의 구조가 가능하도록 수정 필요(로비가 방→서버 매핑을 Redis 등에 기록)
- 영속 저장(MySQL/Redis), 메트릭(Prometheus), 매치메이킹은 아직 없습니다. 게임 루프 안에서 DB를 직접 호출하지 않고 별도 goroutine/큐로 비동기 저장
- Room에 대한 기준을 정리하고 적당한 규모의 참여자가 들어올 수 있도록 구성
- 패킷에 시퀀스/ACK가 없어서 신뢰성은 TCP에 의존합니다. 위치 데이터는 UDP를 통해 처리

## 테스트

```bash
go test -race ./...
go test -fuzz FuzzUnmarshal ./internal/pb      # 선택: 메시지 디코더 퍼징
go test -fuzz '^FuzzRead$' ./internal/packet   # 선택: 패킷 프레임 퍼징 (FuzzReadSealed, FuzzSealedRoundTrip도 같은 방식)
```

`internal/e2e`는 게이트웨이와 게임 서버를 실제로 띄워 방 생명주기, 이동 브로드캐스트, 중복 로그인, ID별 라우팅 오류(연결 유지 확인), 인증/로그인·유휴 타임아웃, 패킷 크기 제한, 레이트리밋, 접속자 상한, 쪼개진/붙은 패킷, 게임 서버 다운 시 동작을 검증합니다. 암호화는 중계 프록시로 실제 전송 바이트를 가로채 채팅·방 이름·플레이어 ID가 보이지 않는지, 그리고 변조·재전송·로그인 후 평문 패킷·잘못된 공개키가 모두 거절되는지 확인합니다. `internal/secure`는 HKDF를 RFC 5869 테스트 벡터로 검증합니다.

```bash
go test -bench . ./internal/secure     # 암호화 비용 측정
```
