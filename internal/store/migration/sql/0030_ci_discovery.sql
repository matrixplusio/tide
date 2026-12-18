-- Where Tide got to in a service's freight when it looks for new images
-- itself, for builds whose pipeline cannot reach it. A row is written the
-- first time a service is looked at, so freight that was already there is
-- never taken for a new build; turning discovery off drops the rows.
--
-- Kargo stamps freight to the second, so "since" alone cannot tell freight
-- already seen in that second from freight that arrived in it later: seen
-- lists the digests of the first kind.
CREATE TABLE ci_discovery_marks (
    env     TEXT NOT NULL,
    service TEXT NOT NULL,
    since   TIMESTAMPTZ NOT NULL,
    seen    JSONB NOT NULL DEFAULT '[]',
    PRIMARY KEY (env, service)
);
