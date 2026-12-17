-- +goose Up
-- +goose StatementBegin

-- The ISRC DI.fm supplied for a like that did not auto-add. Kept so that
-- re-searching the queue later can settle a match by exact recording, the
-- way the first pass would have, instead of falling back to fuzzy scoring
-- only. Empty for rows queued before this column, and for likes DI.fm
-- supplied no ISRC for; both simply re-search without one.
ALTER TABLE review_queue ADD COLUMN isrc TEXT NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE review_queue DROP COLUMN isrc;
-- +goose StatementEnd
