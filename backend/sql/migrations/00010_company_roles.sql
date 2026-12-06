-- +goose Up
-- +goose StatementBegin

-- game_companies carries a role column, so one company can be a title's developer and
-- its publisher. With the old (game_id, company_id) key the second role was refused by
-- the primary key and LinkGameCompany's ON CONFLICT DO NOTHING swallowed it, which
-- quietly dropped the publisher for every self-published title.
ALTER TABLE game_companies DROP CONSTRAINT game_companies_pkey;
ALTER TABLE game_companies ADD PRIMARY KEY (game_id, company_id, role);

-- +goose StatementEnd
-- +goose Down
-- +goose StatementBegin

DELETE FROM game_companies a
    USING game_companies b
    WHERE a.game_id = b.game_id AND a.company_id = b.company_id AND a.role < b.role;

ALTER TABLE game_companies DROP CONSTRAINT game_companies_pkey;
ALTER TABLE game_companies ADD PRIMARY KEY (game_id, company_id);

-- +goose StatementEnd
