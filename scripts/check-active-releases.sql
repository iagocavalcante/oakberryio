-- Read-only preflight for the first upgrade from the legacy oak.db.
-- Matches the migration's choice even when a newer rejected release exists.
-- Never print the manifest, environment, image URL or secret values.
WITH candidates AS (
  SELECT m.app, m.release_id,
         row_number() OVER (
           PARTITION BY m.app ORDER BY m.created_at DESC, m.rowid DESC
         ) AS position
    FROM machines m
    JOIN releases r ON r.id = m.release_id AND r.app = m.app
   WHERE m.state = 'running'
), inventory AS (
  SELECT a.name AS app,
         c.release_id AS selected_release,
         (SELECT max(id) FROM releases WHERE app = a.name) AS last_attempt,
         (SELECT count(*) FROM machines WHERE app = a.name AND state = 'running') AS running,
         (SELECT count(*) FROM machines WHERE app = a.name AND state = 'starting') AS starting,
         CASE WHEN json_valid(a.config) THEN json_extract(a.config, '$.App') END AS configured_app
    FROM apps a
    LEFT JOIN candidates c ON c.app = a.name AND c.position = 1
)
SELECT app, selected_release, last_attempt, running, starting,
       CASE
         WHEN starting > 0 THEN 'wait for deploy or investigate interrupted boot'
         WHEN selected_release IS NULL THEN 'no proven release, deploy with manifest'
         WHEN configured_app IS NOT app THEN 'check manifest identity'
         WHEN running > 1 THEN 'check which VM serves traffic'
         WHEN last_attempt <> selected_release THEN 'verify manifest after later attempt'
         ELSE 'verify manifest against serving VM'
       END AS next_check
  FROM inventory
 ORDER BY app;
