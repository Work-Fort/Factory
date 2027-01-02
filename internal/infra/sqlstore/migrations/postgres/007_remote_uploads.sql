-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- Whether the bytes of an upload wait in object storage. Those from before this
-- are on the disk.
ALTER TABLE uploads ADD COLUMN staged_remote SMALLINT NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE uploads DROP COLUMN staged_remote;
