# CLAUDE.md

이 저장소에서 작업할 때 개인적으로 확인해야 하는 내용입니다. README에는 프로젝트 설명, 구조, 실행·테스트 방법만 둡니다.

## 현재 상태 (2026-12-14)

- 게임 서버는 `internal/gamehost`(공통부)와 `games/<이름>`(게임별 로직)로 나뉩니다. `games/sandbox`(이동·채팅)와 `games/sanctum`(턴제 대전)이 있고, `games/games.go`에 둘 다 등록되어 있습니다.
- sanctum은 대기 → 시작(맵 생성, DB에서 같은 맵 확인) → 배치 → 턴 진행 → 종료(보상, 로그 저장, 전원 로비 이동, 방 닫기)까지 구현되어 있습니다.
- `internal/pb/game.pb.go`는 이번에 진짜 protoc(libprotoc 28.1)와 protoc-gen-go v1.36.12로 다시 생성했습니다(손으로 고친 이전 파일을 대체). 맥의 protoc 버전이 다르면 다시 생성해도 되지만, 그러면 파일 머리의 버전 주석만 바뀝니다.
- 검증은 진짜 protobuf와 MySQL 드라이버 소스로 컴파일한 사본에서 전체 테스트(`-race`)로 했습니다. 이번에 처음으로 스텁 없이 돌려서 이전에 스텁에서만 실패하던 `TestOversizedPacketIsRejected`도 통과합니다.
- **실제 MySQL로는 아직 한 번도 돌리지 못했습니다.** `db/sanctum.sql` 적용 후 `GOSOCKET_TEST_DSN=... go test -tags mysql ./games/sanctum ./internal/store`와 `-tags 'integration mysql'`을 직접 돌려 확인해야 합니다. sanctum의 MySQL 저장소(`games/sanctum/mysql.go`)와 `store.Finish`는 컴파일과 `go vet`만 확인했습니다.
- go.mod/go.sum은 건드리지 않았습니다. `cmd/gameserver`가 `github.com/go-sql-driver/mysql`을 import하므로(lobbyserver와 같음) `go mod tidy`가 필요할 수 있습니다.

## 내가 정한 해석 (규칙에 없던 부분, 확인 필요)

- 방장: 로비에서 게임을 시작한 사람(`CreateRoom.Owner`)입니다. 대기 중 `SANCTUM_START_REQ`는 방장만 보낼 수 있습니다.
- 대기 30초는 방이 만들어진 시점부터이고, 방장이 시작하지 않으면 시간이 끝날 때 자동 시작합니다. 캐릭터가 2명 미만이면 방을 종료합니다.
- 시작 칸 선택: 규칙에 시작 순서가 없어서 맵 생성 직후 20초(`-sanctum-place`) 동안 고르게 했고, 고르지 않으면 서버가 무작위로 정합니다.
- 턴 시간(10초)이 지나면 그 턴은 이동·스킬 없이 넘어갑니다(자동 공격 없음). 쿨다운은 턴을 넘겨도 줄어듭니다.
- 제자리에 머무는 것도 이동으로 인정합니다(막힌 곳에서 갇히지 않게). 다른 캐릭터가 있는 칸으로는 이동할 수 없습니다.
- 스킬은 산·울타리에 막히지 않습니다. 강타는 맵 안의 어느 칸이든 고를 수 있고, 자기 칸은 안 됩니다.
- 크리티컬: 운은 1/1000 단위 확률이고, 크리티컬이면 1.5배와 2배가 반반입니다. 맞는 캐릭터마다 따로 굴립니다. 처음 캐릭터를 만들 때 운을 50~300에서 무작위로 정하고 그 뒤로 유지합니다(`Config.LuckMin/LuckMax`).
- 캐릭터: 유저당 하나, 처음 입장할 때 자동 생성합니다. 닉네임은 `player<유저ID>`로 자동 지정하고, 닉네임을 바꾸는 요청은 아직 없습니다. 체력은 100입니다.
- 보상: 게임이 끝났을 때 살아 있는 모든 캐릭터에게 100을 줍니다(시간 종료여도 같음). 체력이 가장 많은 캐릭터를 승자로 표시합니다. 중간에 나간 캐릭터는 죽은 것으로 처리되어 보상이 없고, 남은 한 명이 되면 그 캐릭터가 보상을 받습니다.
- 게임 도중 `LEAVE_ROOM_REQ`로 나가는 것은 게이트웨이가 처리해 그 캐릭터가 게임에서 빠지는 것(기권)입니다. `SANCTUM_LEAVE_REQ`는 죽은 캐릭터(또는 시작 전)만 허용합니다.
- 맵 크기: 플레이어 수 + 3(5~9). 산 12%, 울타리 15% 정도이고 모든 칸이 서로 이어지도록 다시 만듭니다. 성소는 칸 수의 10%(최소 3개)이고 한 번 켜지면 계속 켜져 있습니다.
- 위치 비공개: 다른 캐릭터의 위치는 보내지 않습니다. 본인에게만 이동 후 위치(`SanctumActNoti.position`)를 알려 줍니다.

## 알려진 한계 / 다음에 할 것

- 게임 로그·보상은 게임이 끝날 때 한 번에 저장합니다. 게임 서버가 도중에 죽으면 그 판의 기록과 보상이 사라집니다. 저장이 실패하면 로그만 남기고 재시도하지 않습니다.
- 방 테이블에 게임 종류 컬럼이 없어서 게임마다 로비(와 방 테이블)를 따로 운영해야 합니다. 한 로비에서 여러 게임을 쓰려면 `room.game` 컬럼과 방 생성 요청의 게임 필드가 필요합니다.
- 로비의 방 정원(`-max-room-players`)이 모든 방에 같습니다. sanctum은 6명 이하로 두어야 합니다(게임 서버는 6명이 넘는 방 생성을 거절합니다).
- 게임이 끝나면 게임 서버가 로비 서버에 Redis inbox로 "방 닫힘" 알림을 보내 로비의 방 상태를 풀어 줍니다. 그 알림이 사라지면(Redis 장애 등) 클라이언트가 `LEAVE_ROOM_REQ`를 보내야 로비에서 다시 방을 만들 수 있습니다.
- 게임 서버가 방을 닫을 때 DB의 방 행을 닫는 것(`OnRoomClose` → `store.Finish`)은 `-dsn`이 있을 때만 합니다.
- `ENTER_GAME_RES`(`JoinedRes`)는 sandbox 위주라 sanctum은 입장 후 `SANCTUM_ROOM_NOTI`로 캐릭터 목록을 보냅니다.
- 틱 주기는 서버 전체 설정(`-tick`)이고 sanctum은 턴 시간 확인에만 씁니다(기본 20/s).
- 로비 서버가 게임 서버에 보내는 방 생성 요청에는 인증이 없습니다(내부망 전제).
- 다른 로비 서버로 가는 알림은 Redis 목록을 100ms마다 폴링하고, TTL이 없어서 비정상 종료 후 키가 남을 수 있습니다.
- 방 해산과 참가가 서로 다른 로비에서 동시에 일어나면 늦게 들어온 사람이 방에 남은 상태가 될 수 있습니다(나가기를 보내면 정리됩니다).
- LB 뒤에서 앱 암호화를 끄는 옵션과 PROXY protocol 파싱은 없습니다.
- **sanctum 쿨다운 규칙 수정 필요 (2026-12-15, react-html5 작업 중 발견)**: 스킬 쿨다운(강타 2 / 대각선 4 / 타격 5턴)이 독립이라 쓸 수 있는 스킬이 하나도 없는 턴이 생깁니다(강타→대각선→타격을 차례로 쓰면 이후 턴에 셋 다 쿨다운). 이때 `SANCTUM_ACT_REQ`로 보낼 수 있는 행동이 없어서 클라이언트는 아무것도 못 하고, 서버는 턴 제한 시간(10초)이 지나 턴을 넘길 때까지 기다리며 그동안 다른 플레이어도 대기합니다. 수정안(택일): (1) 이동만 하는 기본 행동(스킬 없음, 예: `skill=0`)을 항상 허용, (2) 모든 스킬이 쿨다운이면 서버가 이동만 받거나 턴을 바로 건너뜀, (3) 스킬 하나는 쿨다운 없이 쓸 수 있게 규칙 조정. 바꾸면 `games/sanctum` 규칙·테스트·`games/sanctum/README.md`와 react-html5의 `skills.ts`·`mockLink.ts`·안내 문구도 같이 고쳐야 합니다.

## 브라우저 연결 (2026-12-15 추가)

- 게이트웨이 `-ws-listen`으로 WebSocket 수신부(`/ws`)를 엽니다. `internal/wsconn`이 RFC 6455를 표준 라이브러리만으로 구현합니다(go.mod는 건드리지 않았습니다). 업그레이드된 연결은 `net.Conn`으로 `Server.accept`에 그대로 들어가므로 로그인·암호화·IAM 흐름은 TCP와 같습니다. 쓰기 한 번이 바이너리 메시지 하나이고, 읽기는 메시지들을 이어 붙인 바이트 스트림입니다.
- 지원하지 않는 것: 텍스트 메시지(연결을 끊음), 확장(압축 등), 서브프로토콜 협상(`game`을 요청하면 그대로 돌려줄 뿐). 실제 브라우저(Chrome/Firefox)로는 붙여 보지 못했고, `wsconn.Dial`(같은 패키지의 테스트용 클라이언트)로 e2e 테스트했습니다. 브라우저 클라이언트(react-html5 `src/net`, 2026-12-15)는 구현됐고 이 저장소의 `internal/secure`·`internal/packet` 출력과 같은 값(골든)으로 검증했지만, 이 게이트웨이와 실제 브라우저로는 아직 붙여 보지 않았습니다. 접속 주소는 개발 서버의 `/ws` 프록시(Host 헤더 유지, 기본 출처 검사 통과)를 씁니다.
- `Server.accept`는 WebSocket 쪽 고루틴에서도 불리므로, 종료 중에는 `stopMu`/`stopping`으로 새 연결을 받지 않고 `wg.Add`를 그 잠금 안에서 합니다(`reject`는 호출자가 한 `wg.Add`를 넘겨받음).
- 원격 주소는 연결 소켓의 주소입니다. 로드 밸런서 뒤에서는 로드 밸런서 주소가 찍힙니다(`X-Forwarded-For`는 읽지 않음).

## IAM 연동 (2026-12-14 추가, 미검증)

- 게이트웨이 `-iam-url`로 IAM 로그인을 켭니다. 자세한 흐름은 README의 "IAM 연동"에 있습니다. 구현: `internal/iam`(HTTP 클라이언트), `internal/gateway/iam.go`, `internal/store/users.go`(IAM UUID ↔ 숫자 ID), `proto`의 `TOKEN_UPDATE_REQ`(5)·`USER_INFO_REQ`(6)·`USER_INFO_RES`(7), `ERR_SERVICE_DENIED`(20)·`ERR_QUOTA_EXCEEDED`(21), `LoginReq.org_id`, `ErrorRes.retry_after_seconds`. `game.pb.go`를 다시 생성했습니다.
- **IAM 서버(kotlin-iam)와는 아직 붙여보지 않았습니다.** 테스트는 kotlin-iam 컨트롤러 코드(경로, 상태 코드, JSON 필드)를 읽고 흉내 낸 가짜 HTTP 서버로 했습니다. 실제 응답 필드가 다르면 `internal/iam/iam.go`의 JSON 태그를 맞추세요. 특히 쿼터 초과(429)의 `retryAfterSeconds`, `GET /api/usage/services/{code}/access`(이번에 kotlin-iam에 추가, 그쪽도 미검증)를 확인하세요.
- 실제 MySQL의 `iam_user` 테이블(`db/schema.sql` 끝)은 만들어 보지 못했습니다. `GOSOCKET_TEST_DSN=... go test -tags mysql ./internal/store`의 `TestMySQLUsers`로 확인하세요.
- 차감 시점은 `ENTER_GAME_REQ`(게임 서버로 이전, 룸 입장)이고 로그인에는 차감이 없습니다. 비용은 `-iam-usage-seconds`(기본 180초, sanctum 게임 시간 3분과 같게)입니다. 게임 길이와 비용을 연동하지는 않았습니다.
- 같은 룸 재입장은 차감하지 않습니다(`Location.Paid == Location.Room`). 이를 위해 레지스트리에 `room`·`paid` 필드, `SetUserGame`, `SetUserPaid`, `EnterLobby`를 추가했고, 로비에서 게임을 시작할 때 룸 ID를 기록합니다. 게임 중인 사용자가 다시 로그인하면 위치를 로비로 덮어쓰지 않고 게임 위치를 유지합니다(`EnterLobby`). 로비로 돌아가면 `room`·`paid`를 지웁니다.
- 2026-12-14 추가: `CREATE_ROOM_REQ`·`JOIN_ROOM_REQ`·`START_GAME_REQ`는 `Server.forward`에서 로비로 넘기기 전에 `requireQuota`(`internal/gateway/iam.go`)로 IAM `GET .../access?seconds=<usage-seconds>`를 부릅니다(차감 없음). IAM이 `quota_exceeded`와 `retryAfterSeconds`를 주면 `ERR_QUOTA_EXCEEDED`로 거절합니다. kotlin-iam의 `seconds` 파라미터는 아직 컴파일·실행해 보지 못했습니다(`checkQuota` 분리 포함). 이 확인은 요청마다 IAM 호출 1회가 늘어납니다. 확인과 차감 사이에 다른 곳에서 쿼터가 소진될 수 있으므로 `ENTER_GAME_REQ` 차감과 로비 복귀는 그대로 마지막 방어선입니다. `iam.CheckAccess`의 시그니처가 `seconds`를 받도록 바뀌었습니다.
- 쿼터가 모자라거나 플랜 거절(`ERR_QUOTA_EXCEEDED`, `ERR_SERVICE_DENIED`)이면 게이트웨이가 로비에 `KindLeave`를 보내 방 좌석을 돌려주고 로비로 돌려보냅니다(`LEFT_RES`). 방 만들기·들어가기·시작 단계에서 먼저 막지만, 확인 뒤에 쿼터가 소진되면 입장에서 걸려 로비로 돌아옵니다. 게임 서버가 잡아 둔 그 사람 자리는 예약 만료로 사라집니다.
- 한계: 환급은 게임 서버가 "제공하지 못함"(`link.LeaveUnserved`)을 표시해 로비로 돌려보낸 경우(`turnAway`, sanctum의 늦은 참석자와 시작 전 종료)에만 합니다. 환급 시점에 연결이 이미 끊겼거나 access token이 만료됐으면 환급은 실패하고 로그만 남습니다(재시도 없음). 환급 요청은 별도 고루틴에서 부릅니다. 링크 읽기 고루틴을 막지 않기 위해서입니다. 게임에 한 번 들어갔다가 연결이 끊긴 플레이어는 다시 로그인해 같은 룸에 입장을 요청해도 게임 서버가 참석자로 받아 주지 않고 로비로 돌려보냅니다(차감은 되지 않음). 게임 중 재접속(다시 들어와 이어서 하기)은 게임 서버가 지원하지 않습니다. 게임 서버와 로비 서버는 사용자 토큰을 모릅니다(토큰은 게이트웨이만 갖고 있고, 서버끼리는 숫자 플레이어 ID만 씁니다).
- 토큰 수명 중 로그아웃·비활성화는 IAM 쪽에서 요청마다 확인하므로 다음 `USER_INFO_REQ`나 입장 때 반영됩니다. 게이트웨이는 이미 입장한 게임 중간에 토큰을 다시 확인하지 않습니다.

## VS Code 디버그 설정 (2026-12-15)

- `.vscode/launch.json`(`.gitignore`의 `.vscode/` 때문에 git에는 올라가지 않음, golang.go 확장 필요). 구성: lobbyserver, gameserver(sandbox/sanctum), gateway(dev 인증 / IAM 로그인), testclient(TCP 2명, WebSocket), 현재 파일·선택한 테스트 디버그. 복합 구성 "go-socket 전체 (dev)"는 로비+게임+게이트웨이를 한 번에 띄웁니다(메모리 저장소, `-dev` 인증).
- Redis/MySQL을 쓰려면 루트의 `.env`(git 제외, 템플릿은 `.env.example`)에 `REDIS_ADDR`, `LOBBY_DSN`, `GAME_DSN`을 둡니다(`envFile`로 읽음). 이 설정은 VS Code에서 실행해 보지 못했습니다. 테스트 클라이언트는 통합 터미널에서 입력을 받습니다.

## 다음 단계 (README.md에서 옮김, 2026-12-15)

- 간단한 로직 구현
- 로비 서버가 비정상 종료될 때 남는 참가자 수를 정리하는 방법(인스턴스 하트비트/TTL)
- 상태관리: 유저의 상태가 변하면 해당 내용을 캐시에 저장 (TTL 정책)
- 재접속이 확인되는 경우(세션이 있는 유저의 재접속)시 상태 복구. 복구 위치는 규칙에 따라 변동
- 방 목록 외의 영속 저장(유저 데이터 등), 메트릭(Prometheus), 매치메이킹은 아직 없습니다. 게임 루프 안에서 DB를 직접 호출하지 않고 별도 goroutine/큐로 비동기 저장
- Room에 대한 기준을 정리하고 적당한 규모의 참여자가 들어올 수 있도록 구성
- 패킷에 시퀀스/ACK가 없어서 신뢰성은 TCP에 의존합니다. 위치 데이터는 UDP를 통해 처리
- 2026-12-15 리뷰 반영: (1) 환급: 위 한계 항목. `RoomEnv.Eject/End`는 환급 없음, `EjectUnserved/EndUnserved`는 환급. sanctum은 `finish`에서 게임이 시작되지 않았으면(`!played`) `EndUnserved`를 씁니다. (2) `requireQuota`의 IAM 답을 연결마다 `QuotaCacheTTL`(기본 3초, 음수면 끄기) 동안 재사용합니다. 토큰 갱신·입장 차감 때 비웁니다. 거절 답을 재사용하면 `retry_after_seconds`가 최대 3초 낡을 수 있습니다. (3) sanctum `Reward`는 0이 "보상 없음"입니다(기본 100은 `-sanctum-reward` 플래그 쪽). 음수는 `Config.Validate`가 거부하고 `cmd/gameserver`가 시작 때 종료합니다. `sanctum.Config`를 직접 만드는 코드는 `Reward`를 명시해야 합니다.
