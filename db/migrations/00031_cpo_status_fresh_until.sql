-- +goose Up
-- Heartbeat for polled live-status sources. A poll writes only the statuses that
-- changed, so an unchanged charger's own status row ages while each poll keeps
-- confirming it. A successful availability pass of a frequently polled source
-- sets this to "now + a window scaled to its poll interval"; until then its
-- statuses read as current, the way last_push_at does for push sources.
ALTER TABLE cpo ADD COLUMN status_fresh_until timestamptz;

-- +goose Down
ALTER TABLE cpo DROP COLUMN status_fresh_until;
