-- go-socket 로비 서버용 스키마.
--
--   mysql -h 127.0.0.1 -P 4406 -u <user> -p < db/schema.sql
--
-- room: 방 목록. 로비 서버가 여러 대일 수 있어서 DB가 기준이고, 로비 서버는
-- 방 정보를 따로 들고 있지 않는다. 방이 생기면 INSERT(status 1, participants 1),
-- 참가는 participants + 1 (정원 미만일 때만), 퇴장은 participants - 1 이며
-- 마지막 사람이 나가면 같은 UPDATE 에서 status 를 0(비활성)으로 바꾼다.
-- 방 목록은 status = 1 인 행이다. 방장이 게임을 시작하면 status 가 2(게임 중)가 되고
-- (UPDATE ... WHERE id = ? AND uid = ? AND status = 1 한 번이라 한 번만 성공한다),
-- 목록과 참가에서 빠진다. 게임 서버를 못 찾으면 1로 되돌린다. 게임 중인 방도 마지막
-- 사람이 나가면 0이 된다. 로비 서버는 시작할 때 이 테이블을 건드리지 않는다.
CREATE DATABASE IF NOT EXISTS go_socket DEFAULT CHARACTER SET utf8mb4;
USE go_socket;

CREATE TABLE IF NOT EXISTS room (
    id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT '방 ID (sequence)',
    name         VARCHAR(1024)   NOT NULL COMMENT '방 이름',
    uid          BIGINT UNSIGNED NOT NULL COMMENT '방을 만든 유저 ID',
    participants INT UNSIGNED    NOT NULL DEFAULT 0 COMMENT '참가자 수',
    max_players  INT UNSIGNED    NOT NULL DEFAULT 0 COMMENT '방의 정원. 0이면 정원 지정 없음(로비 설정 정원, 인원 제한 없이 시작)',
    status       TINYINT UNSIGNED NOT NULL DEFAULT 1 COMMENT '0: 비활성, 1: 활성, 2: 게임 중',
    created_at   DATETIME        NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at   DATETIME        NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    KEY idx_room_uid (uid),
    KEY idx_room_status (status)
) ENGINE = InnoDB
  DEFAULT CHARSET = utf8mb4;

-- 이미 room 테이블을 만들어 둔 DB는 아래만 실행하면 된다.
--   ALTER TABLE room
--       ADD COLUMN max_players INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '방의 정원. 0이면 정원 지정 없음' AFTER participants;
--   ALTER TABLE room
--       ADD COLUMN status TINYINT UNSIGNED NOT NULL DEFAULT 1 COMMENT '0: 비활성, 1: 활성' AFTER participants,
--       ADD KEY idx_room_status (status);

-- iam_user: IAM(kotlin-iam) 계정과 게임이 쓰는 숫자 유저 ID(uid)의 연결. IAM 계정 ID 는 UUID 이고
-- room.uid, sanctum_character.uid 는 숫자라서, 게이트웨이가 IAM 로그인 때 처음 보는 계정에
-- 다음 번호를 주고 이후에는 같은 번호를 쓴다. iam_id 유니크라서 게이트웨이가 여러 대여도 계정당 한 행이다.
CREATE TABLE IF NOT EXISTS iam_user (
    uid        BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT '게임에서 쓰는 유저 ID',
    iam_id     CHAR(36)        NOT NULL COMMENT 'IAM 계정 ID (UUID)',
    created_at DATETIME        NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (uid),
    UNIQUE KEY uk_iam_user_iam_id (iam_id)
) ENGINE = InnoDB
  DEFAULT CHARSET = utf8mb4;
