// Package sanctum is the second game: a turn-based fight on an N x N board.
//
// # Rules
//
// Board and players
//   - The map is an N x N grid, 5 x 5 for two players up to 9 x 9 for six
//     (SizeFor). Mountains cannot be entered; fences on the edge between two
//     cells block moving across it, so the board can be a maze. The map is
//     made at random when the game starts and every walkable cell can be
//     reached from every other one. A few cells are sanctums.
//   - Where the characters stand is secret. Everybody sees who was hit and
//     which sanctums have lit up: a sanctum lights when an attack covers it,
//     and stays lit.
//
// Characters
//   - A player has one character, made when they first enter a sanctum room
//     (nickname, health, luck, game money; see Character). Luck is the chance
//     of a critical hit in 1/1000, rolled once at creation.
//   - Every character has three skills: Strike (the 8 cells around, 10
//     damage, usable every 2 turns), Diagonal (the four diagonals to the edge
//     of the map, 15, every 4 turns) and Smite (one chosen cell anywhere on
//     the map, 30, every 5 turns). Skills do not stop at mountains or fences.
//   - A hit that is critical does 1.5 or 2 times the damage.
//
// A game
//  1. Waiting: the room waits up to WaitTime (30 s) for the creator to start
//     the game (SANCTUM_START_REQ); at the end of the wait it starts by
//     itself. At least two characters are needed, otherwise the room ends.
//  2. Starting: the map is made and looked up in the database by its hash;
//     it is stored only if it is new.
//  3. Placing: the characters choose their start cells (PlaceTime, 20 s);
//     the ones that did not get a random free cell.
//  4. Playing: the characters take turns in the order they entered. A turn is
//     TurnTime (10 s): the character moves one cell (or stays) and must then
//     use a skill, in one SANCTUM_ACT_REQ. A turn that runs out is skipped (with
//     TurnTime NoTurnLimit there is no limit: the game waits for the character). A
//     character without health is out; it may ask to go to the lobby
//     (SANCTUM_LEAVE_REQ). A character that leaves is out as well.
//  5. The game ends after GameTime (3 min) or when one character is left.
//     Every character that is alive gets Reward (100) game money; the one with
//     the most health is the winner. Everybody is sent to the lobby and the
//     room is closed.
//
// What is stored (see db/sanctum.sql): the characters, the maps (once each),
// every game with who played it with which character on which map, and an
// action log of every turn with its hits. The game and the rewards are written
// when the game ends, in one transaction (Store.SaveGame).
//
// Bots: a room that still has seats BotConfig.Wait after it was made is filled
// up with bots, and the game starts (see BOTS.md). A bot is a character played
// by the server; it takes no part in the stored characters and rewards.
//
// # Messages
//
// IDs 1200-1299 (internal/pb, proto/game.proto): the requests SANCTUM_START_REQ,
// SANCTUM_PLACE_REQ, SANCTUM_ACT_REQ and SANCTUM_LEAVE_REQ, and the
// notifications SANCTUM_ROOM_NOTI, SANCTUM_MAP_NOTI, SANCTUM_PLACED_RES,
// SANCTUM_TURN_NOTI, SANCTUM_ACT_NOTI and SANCTUM_END_NOTI.
//
// # Layout
//
//	sanctum.go    Game, Config
//	board.go      the grid, mountains, fences, sanctums, map generation and hash
//	skills.go     the three skills, their areas and critical hits
//	room.go       gamehost.RoomLogic: the phases above
//	bot.go        the bots that fill a room (BOTS.md): levels, what a bot knows, its choice of action
//	store.go      Store, the in-memory store
//	mysql.go      the MySQL store
package sanctum
