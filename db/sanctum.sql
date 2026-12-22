-- sanctum 게임용 스키마. 게임 서버가 사용한다 (db/schema.sql 과 같은 go_socket DB).
--
--   mysql -h 127.0.0.1 -P 4406 -u <user> -p < db/sanctum.sql
--
-- sanctum_character : 유저(uid)당 캐릭터 1개. 처음 게임에 들어올 때 만들어지고(닉네임,
--                     체력, 운은 그때 정해짐) 이후에는 게임 머니(money)만 보상으로 늘어난다.
-- sanctum_map       : 생성된 맵. 같은 맵(크기, 산, 울타리, 성소가 모두 같음)은 hash 가 같아서
--                     한 번만 저장된다. 게임을 시작하면 새 맵의 hash 가 있는지 보고 없을 때만 저장한다.
-- sanctum_game      : 플레이한 게임 1건 (어느 방, 어느 맵, 언제, 어떻게 끝났는지).
-- sanctum_game_member : 그 게임에 어떤 유저(uid)가 어떤 캐릭터로 참가했고 결과가 어땠는지.
-- sanctum_action_log  : 턴마다 이동하고 스킬을 쓴 결과. hits 는 맞은 캐릭터와 피해(JSON),
--                     lit 은 그 행동으로 새로 켜진 성소(JSON).
--
-- 게임 로그(game, game_member, action_log)와 보상(character.money)은 게임이 끝날 때
-- 한 트랜잭션으로 기록된다.
CREATE DATABASE IF NOT EXISTS go_socket DEFAULT CHARACTER SET utf8mb4;
USE go_socket;

-- 이미 sanctum_character 테이블을 만들어 둔 DB(운영 DB 포함)는 게임 서버를 배포하기 *전에* 아래를
-- 한 번 실행해야 한다. 컬럼이 없으면 캐릭터를 읽을 때 "Unknown column 'shape'" 오류가 나서
-- 모두가 게임에 들어갈 수 없다. (CREATE TABLE IF NOT EXISTS 는 이미 있는 테이블을 바꾸지 않는다.)
--   ALTER TABLE sanctum_character
--       ADD COLUMN shape TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '당고 모양' AFTER luck,
--       ADD COLUMN face  TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '당고 얼굴' AFTER shape,
--       ADD COLUMN color TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '당고 색깔' AFTER face;
-- 이미 적용했는지는 SHOW COLUMNS FROM sanctum_character LIKE 'shape'; 로 확인한다.
CREATE TABLE IF NOT EXISTS sanctum_character (
    id         BIGINT UNSIGNED  NOT NULL AUTO_INCREMENT,
    uid        BIGINT UNSIGNED  NOT NULL COMMENT '유저 ID',
    nickname   VARCHAR(24)      NOT NULL,
    health     INT UNSIGNED     NOT NULL COMMENT '게임을 시작할 때의 체력',
    luck       INT UNSIGNED     NOT NULL COMMENT '크리티컬 확률 (1/1000 단위)',
    shape      TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '당고 모양',
    face       TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '당고 얼굴',
    color      TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '당고 색깔',
    money      BIGINT UNSIGNED  NOT NULL DEFAULT 0 COMMENT '게임 머니',
    created_at DATETIME         NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME         NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    UNIQUE KEY uk_sanctum_character_uid (uid)
) ENGINE = InnoDB
  DEFAULT CHARSET = utf8mb4;

CREATE TABLE IF NOT EXISTS sanctum_map (
    id         BIGINT UNSIGNED  NOT NULL AUTO_INCREMENT,
    hash       CHAR(64)         NOT NULL COMMENT '맵 내용의 SHA-256 (16진수)',
    size       TINYINT UNSIGNED NOT NULL COMMENT '한 변의 칸 수',
    data       MEDIUMTEXT       NOT NULL COMMENT '맵 내용 (JSON: size, mountains, fences, sanctums)',
    created_at DATETIME         NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    UNIQUE KEY uk_sanctum_map_hash (hash)
) ENGINE = InnoDB
  DEFAULT CHARSET = utf8mb4;

CREATE TABLE IF NOT EXISTS sanctum_game (
    id         BIGINT UNSIGNED  NOT NULL AUTO_INCREMENT,
    room_id    BIGINT UNSIGNED  NOT NULL COMMENT 'room.id',
    map_id     BIGINT UNSIGNED  NULL COMMENT '맵을 저장하지 못했으면 NULL',
    players    TINYINT UNSIGNED NOT NULL,
    end_reason TINYINT UNSIGNED NOT NULL COMMENT '1: 한 명만 남음, 2: 시간 종료, 3: 모두 나감',
    started_at DATETIME         NOT NULL,
    ended_at   DATETIME         NOT NULL,
    PRIMARY KEY (id),
    KEY idx_sanctum_game_room (room_id),
    KEY idx_sanctum_game_map (map_id)
) ENGINE = InnoDB
  DEFAULT CHARSET = utf8mb4;

CREATE TABLE IF NOT EXISTS sanctum_game_member (
    id           BIGINT UNSIGNED  NOT NULL AUTO_INCREMENT,
    game_id      BIGINT UNSIGNED  NOT NULL,
    uid          BIGINT UNSIGNED  NOT NULL,
    character_id BIGINT UNSIGNED  NOT NULL,
    nickname     VARCHAR(24)      NOT NULL,
    luck         INT UNSIGNED     NOT NULL,
    start_health INT UNSIGNED     NOT NULL,
    final_health INT UNSIGNED     NOT NULL,
    alive        TINYINT(1)       NOT NULL,
    winner       TINYINT(1)       NOT NULL,
    reward       BIGINT UNSIGNED  NOT NULL DEFAULT 0,
    turn_order   TINYINT UNSIGNED NOT NULL COMMENT '턴 순서 (1부터)',
    PRIMARY KEY (id),
    KEY idx_sanctum_member_game (game_id),
    KEY idx_sanctum_member_uid (uid),
    KEY idx_sanctum_member_character (character_id)
) ENGINE = InnoDB
  DEFAULT CHARSET = utf8mb4;

CREATE TABLE IF NOT EXISTS sanctum_action_log (
    id           BIGINT UNSIGNED  NOT NULL AUTO_INCREMENT,
    game_id      BIGINT UNSIGNED  NOT NULL,
    seq          INT UNSIGNED     NOT NULL COMMENT '게임 안에서의 순서 (1부터)',
    turn         INT UNSIGNED     NOT NULL,
    uid          BIGINT UNSIGNED  NOT NULL,
    character_id BIGINT UNSIGNED  NOT NULL,
    from_x       SMALLINT         NOT NULL,
    from_y       SMALLINT         NOT NULL,
    to_x         SMALLINT         NOT NULL,
    to_y         SMALLINT         NOT NULL,
    skill        TINYINT UNSIGNED NOT NULL COMMENT '0: 턴을 넘김, 1: 기본 공격, 2: 대각선, 3: 강타',
    target_x     SMALLINT         NOT NULL COMMENT '강타의 대상 칸, 그 외 -1',
    target_y     SMALLINT         NOT NULL,
    skipped      TINYINT(1)       NOT NULL,
    hits         JSON             NOT NULL,
    lit          JSON             NOT NULL,
    acted_at     DATETIME         NOT NULL,
    PRIMARY KEY (id),
    KEY idx_sanctum_action_game (game_id, seq)
) ENGINE = InnoDB
  DEFAULT CHARSET = utf8mb4;
