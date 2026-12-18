-- A Telegram message mentions a person by their numeric user id. No IdP
-- carries it, so an administrator enters it; there is no source column.
ALTER TABLE users
    ADD COLUMN telegram_id text CHECK (telegram_id ~ '^[1-9][0-9]{0,15}$');
