# sandbox

첫 번째 게임이자 새 게임을 만들 때 보는 참고용 게임입니다. 100 x 100 필드 위를 이동하고 채팅합니다.

- 메시지 ID는 1100~1199이고 공용 메시지(`MOVE_REQ`, `CHAT_REQ`와 그 알림)를 씁니다(`proto/game.proto`).
- 게임 서버의 기본 게임이며 `go run ./cmd/gameserver -game sandbox`로 실행합니다. 로비는 `go run ./cmd/lobbyserver -game sandbox`입니다.
- 새 게임을 만드는 방법은 루트 README의 "게임 구조와 새 게임 추가"를 보세요. `sandbox.go`가 `Game`, `room.go`가 `RoomLogic`입니다.
