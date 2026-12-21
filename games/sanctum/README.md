# sanctum

N x N 칸(2명 5x5 ~ 6명 9x9)에서 2~6명이 턴제로 싸우는 게임입니다. 코드 구성은 `doc.go`에 있습니다.

| 단계 | 내용 |
|---|---|
| 대기 | 방이 만들어지면 최대 30초(`-sanctum-wait`) 기다립니다. 방장(로비에서 게임을 시작한 사람)이 `SANCTUM_START_REQ`를 보내면 바로 시작하고, 보내지 않으면 시간이 끝날 때 시작합니다. 캐릭터가 2명 미만이면 방을 종료하고 로비로 보냅니다. |
| 시작 | 맵을 만들고 맵 내용의 해시로 DB에서 같은 맵을 찾습니다. 없을 때만 저장하고, 있으면 그 맵의 ID를 씁니다. 같은 맵은 한 번만 저장됩니다. |
| 배치 | 캐릭터마다 산이 아니고 비어 있는 칸을 시작 칸으로 고릅니다(`SANCTUM_PLACE_REQ`, 20초). 고르지 않으면 서버가 정합니다. |
| 진행 | 입장 순서대로 한 명씩 10초(`-sanctum-turn`) 안에 한 칸 이동(제자리 가능)하고 스킬을 하나 반드시 씁니다(`SANCTUM_ACT_REQ`). 시간이 지나면 그 턴은 넘어갑니다. 스킬 범위 안에 다른 캐릭터가 있으면 체력이 줄고, 크리티컬(운 확률)이면 1.5배 또는 2배입니다. 범위 안의 성소는 켜지고, 켜진 성소 목록이 모두에게 전달됩니다. 캐릭터의 위치는 본인에게만 알려 줍니다. 체력이 0이 된 캐릭터는 턴에서 빠지고, `SANCTUM_LEAVE_REQ`로 로비로 갈 수 있습니다. |
| 종료 | 3분(`-sanctum-time`)이 지나거나 한 명만 남으면 끝납니다. 살아 있는 캐릭터에게 게임 머니 100(`-sanctum-reward`)을 주고(체력이 가장 많은 캐릭터가 승자), 결과(`SANCTUM_END_NOTI`)를 보낸 뒤 모두를 로비로 보내고 방을 닫습니다. |

스킬은 세 가지입니다: 주변 8칸 기본 공격(피해 10, 2턴마다), 대각선 끝까지(15, 4턴마다), 지정한 한 칸 강타(30, 5턴마다). 쿨다운은 그 캐릭터 자신의 턴 기준입니다.

저장되는 것(`db/sanctum.sql`): 캐릭터(유저당 하나: 닉네임, 체력, 운(1/1000 단위 크리티컬 확률), 게임 머니, 생성일, 수정일), 맵, 게임 한 판(어느 방, 어느 맵, 시작·종료 시각, 종료 사유), 참가자(어떤 유저가 어떤 캐릭터로 참가했고 결과가 어땠는지), 행동 로그(턴마다 이동 전후 칸, 쓴 스킬과 대상 칸, 맞은 캐릭터와 피해·크리티컬·남은 체력, 새로 켜진 성소). 게임 로그와 보상은 게임이 끝날 때 한 트랜잭션으로 기록됩니다. DB 작업은 방 밖의 worker가 처리하므로 DB가 느려도 게임 진행은 막히지 않습니다.

게임이 끝나면 클라이언트는 `MOVE_TO_LOBBY_NOTI`와 `ROOM_CLOSED_NOTI`를 받고, 그 시점부터 로비에서 방을 새로 만들거나 참가할 수 있습니다. 게임 도중 `LEAVE_ROOM_REQ`를 보내면 그 캐릭터는 게임에서 빠진 것으로 처리됩니다(접속 종료와 같습니다).

## 봇

방이 만들어진 지 1분이 지나도 자리가 남아 있으면 서버가 봇을 넣어 게임을 시작합니다. 봇은 4개 레벨이 있고 지금은 1레벨만 들어갑니다. 투입 조건, 레벨별 동작, 설정 값, 실행 옵션, 테스트는 [BOTS.md](BOTS.md)에 있습니다.

## 메시지

게임 메시지 ID는 1200~1299입니다(`proto/game.proto`).

| ID | 이름 | 방향 | 내용 |
|---|---|---|---|
| 1200 | `SANCTUM_START_REQ` | 클라이언트 → 서버 | 방장이 대기 시간이 끝나기 전에 시작합니다(본문 없음). |
| 1201 | `SANCTUM_PLACE_REQ` | 클라이언트 → 서버 | 시작 칸을 고릅니다. |
| 1202 | `SANCTUM_ACT_REQ` | 클라이언트 → 서버 | 한 칸 이동하고 스킬을 씁니다. |
| 1203 | `SANCTUM_LEAVE_REQ` | 클라이언트 → 서버 | 로비로 돌아갑니다(허용될 때). |
| 1210 | `SANCTUM_ROOM_NOTI` | 서버 → 클라이언트 | 단계, 마감 시각, 캐릭터 목록 |
| 1211 | `SANCTUM_MAP_NOTI` | 서버 → 클라이언트 | 생성된 맵 |
| 1212 | `SANCTUM_PLACED_RES` | 서버 → 클라이언트 | 서버가 받아들인 본인의 시작 칸 |
| 1213 | `SANCTUM_TURN_NOTI` | 서버 → 클라이언트 | 지금 누구의 턴인지 |
| 1214 | `SANCTUM_ACT_NOTI` | 서버 → 클라이언트 | 그 턴에 일어난 일(이동, 스킬, 피해, 켜진 성소) |
| 1215 | `SANCTUM_END_NOTI` | 서버 → 클라이언트 | 결과. 이어서 로비 이동 알림이 옵니다. |

## 실행

sanctum을 실행하려면 게임 서버와 로비를 모두 그 게임으로 띄우고, 로비의 방 정원을 6 이하로 둡니다. 두 서버가 같은 DB(`-dsn`)를 보고, 게임 서버는 게임이 끝난 방을 방 테이블에서 닫고 캐릭터·맵·로그를 같은 DB에 씁니다.

```bash
go run ./cmd/lobbyserver -game sanctum -max-room-players 6 -dsn 'user:pass@tcp(127.0.0.1:4406)/go_socket'
go run ./cmd/gameserver -game sanctum -dsn 'user:pass@tcp(127.0.0.1:4406)/go_socket' -sanctum-time 3m -sanctum-turn 10s
```

게임 서버 옵션(sanctum): `-dsn`(환경 변수 `GAME_DSN`, 비우면 메모리), `-sanctum-wait`(대기 30s), `-sanctum-place`(배치 20s), `-sanctum-turn`(환경 변수 `SANCTUM_TURN`, 턴 10s, 0이면 시간 제한 없이 캐릭터가 행동할 때까지 기다림. 게임 시간 `-sanctum-time`은 그대로 적용), `-sanctum-time`(게임 시간 3m), `-sanctum-reward`(보상 100, 0이면 보상 없음, 음수는 시작 때 거부), `-sanctum-bot-wait`(봇 투입 1m, 0이면 봇 없음), `-sanctum-bot-fill`(봇 포함 총 인원, 0은 방 정원), `-sanctum-bot-think`(봇 턴 대기 1s). `-dsn`이 없으면 캐릭터·맵·로그를 프로세스 안에만 두고 방 테이블도 닫지 않습니다(개발용).

## 코드 구성

```
sanctum.go    Game, Config
board.go      칸, 산, 울타리, 성소, 맵 생성과 해시
skills.go     세 스킬의 범위와 크리티컬
room.go       gamehost.RoomLogic: 위의 단계들
bot.go        방을 채우는 봇(BOTS.md)
store.go      메모리 저장소
mysql.go      MySQL 저장소
```

## 테스트

```bash
go test ./games/sanctum                      # 맵, 스킬, 방 진행, 봇 단위 테스트
BOT_GAMES=600 go test -run TestBotTournament -v ./games/sanctum   # 봇 레벨 대전표
GOSOCKET_TEST_DSN='user:pass@tcp(127.0.0.1:4406)/go_socket_test' go test -tags mysql ./games/sanctum   # MySQL 저장소 (db/sanctum.sql 적용 필요)
```

게이트웨이·로비·게임 서버를 거치는 한 판은 `internal/e2e`의 sanctum 테스트가 확인합니다.
