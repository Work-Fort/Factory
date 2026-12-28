-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- registry:pin manages the pins below a prefix, which it needs and no other
-- capability has. It can't be granted on the service: the check from
-- 002_pins.sql allows only registry:admin and registry:gc there.
ALTER TABLE grants ADD COLUMN pin_prefix TEXT NOT NULL DEFAULT ''
	CHECK ((capability = 'registry:pin' AND pin_prefix <> '') OR (capability <> 'registry:pin' AND pin_prefix = ''));

-- The prefix of the grants that may change a pin. Pins from before have none,
-- so only admins may: their names don't say whose they are.
ALTER TABLE pins ADD COLUMN owner_scope TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE pins DROP COLUMN owner_scope;
DELETE FROM grants WHERE capability = 'registry:pin';
ALTER TABLE grants DROP COLUMN pin_prefix;
