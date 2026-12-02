# API

JSON over HTTP under `/api/v1`. Authenticate with a session cookie, or `Authorization: Bearer pbk_…` (Settings →
Tokens), or a Pocket Core token. Everything except `/overview`, `/widget` and the `/pocket/…` routes needs an admin.

| | |
|---|---|
| `GET /overview` | health (`ok` / `warning` / `error` / `empty`), issues; admins also get jobs, repositories, connections, recent and running runs |
| `GET /widget` | a small summary for a Homepage `customapi` card: `health`, `issues`, `last_backup_ago`, `stored` |
| `GET/POST /jobs`, `GET/PUT/DELETE /jobs/{id}` | jobs (with `source_ids`, `copies`, `next_run`, `last_run`, `last_good`, `running`) |
| `POST /jobs/{id}/run` | start now → the run (202) |
| `POST /jobs/{id}/copies`, `PUT/DELETE /jobs/{id}/copies/{cid}` | copies after each snapshot |
| `GET/POST /sources`, `PUT/DELETE /sources/{id}`, `POST /sources/{id}/run` | what to protect; capture one now |
| `GET /discover` | suggested sources from what is running |
| `GET/POST /repositories`, `GET/PUT/DELETE /repositories/{id}` | restic repositories (`create: true` makes a new one with a generated password) |
| `POST /repositories/{id}/action` | `{"action": "check" | "prune" | "unlock" | "stats" | "init" | "mount" | "unmount" | "resume" | "pause"}` |
| `POST /repositories/{id}/password` | the repository password |
| `GET /repositories/{id}/snapshots` | newest first |
| `GET /repositories/{id}/ls?snapshot=&path=` | one folder of a snapshot |
| `GET /repositories/{id}/download?snapshot=&path=[&zip=1]` | a file, or a folder as a zip |
| `POST /repositories/{id}/restore` | `{"snapshot", "paths": [...], "target": "/" or a folder, "overwrite": "never"…}` |
| `GET /repositories/{id}/report` | size per app of the newest snapshot |
| `GET/POST /connections`, `PUT/DELETE /connections/{id}` | clouds and servers; `POST /connections/{id}/test`, `GET /connections/{id}/browse?path=` |
| `GET /connections/kinds`, `GET /connections/importable`, `POST /connections/import` | kinds and their fields; import from an rclone.conf |
| `GET /connections/oauth/{kind}/start` | sign in to Google Drive, OneDrive or Dropbox |
| `GET /runs?job=&repository=&kind=&status=&before=&limit=`, `GET /runs/{id}`, `POST /runs/{id}/cancel` | runs with steps and log |
| `GET /coverage`, `POST /coverage/skip` | which running apps a backup covers |
| `GET /backrest`, `POST /backrest/import`, `GET/POST /backrest/hooks` | Backrest underneath |
| `POST /hooks/backrest` | what Backrest's hooks call (see [backrest.md](backrest.md)) |
| `GET /browse?path=&dirs=1` | the box's folders (picker) |
| `GET/PUT /integrations` | Homepage report files |

## Pocket Search, Pocket Day and Pocket Hub

The shared routes every Pocket app answers in the same shape (`docs/capabilities.md` in Pocket Core). They only
read. A Pocket Core link token with `pocket:search`, `pocket:day` or `pocket:widget` reaches its one route and
`/auth/me`, nothing else; `backups:read` does not open them.

| | |
|---|---|
| `GET /pocket/search?q=&limit=` | jobs and sources by name (a source also by its app): `kind` `job` or `source`, `snippet` = when it runs · how the last run went · size; jobs open `/jobs/{id}`, sources `/sources` |
| `GET /pocket/day/{YYYY-MM-DD}[?tz=]` | the backups and cloud pulls that started that day: `kind` `succeeded`, `failed`, `stopped` or `running`, `sub` = job · size added, a summary such as "Nightly backup succeeded, 1.2 GB added" |
| `GET /pocket/widget` | each job that is on with its last run, failed first, then overdue, then the rest; `line` such as "All backups fine, last at 03:12" or "Nightly failed last night" |

Search and day answer only an admin (empty for anyone else); the widget gives anyone else one line, whether the
backups are fine, as `/overview` does. Snapshots are not searched: that would read every repository with restic.

## Pocket Insights: the box's backup numbers (admins only)

`GET /pocket/homelab?since=YYYY-MM-DD` answers the server-wide read for admins (`docs/homelab.md` in Pocket Core).
`since` defaults to 90 days back and goes at most 400 days back; anything that is not a date is a 400.

- **Who:** a Pocket Core link token with `homelab:admin-read` whose person is an admin in Core (the introspected
  `user.role`), or an admin signed in here. Anyone else gets `403 {"error": "admins only"}`. That scope reaches
  only this route (not even `/auth/me`), and no other scope (`backups:read`, `jobs:*`, `pocket:*`, `move:*`)
  reaches this route.
- **`days`:** per UTC day and backup job (`name` = the job's name), non-zero rows only: `backup_runs` (backups and
  cloud pulls that ended; checks, prunes, one-source try-outs and restore tests are not counted), `backup_failed`
  (status failed, or warning = some sources failed), `backup_bytes` (bytes the runs added to the repository),
  `backup_seconds` (how long they took). A cancelled run counts as a run, not a failure.
- **`events`:** `backup_failed`, newest first, at most 2,000 (`complete` is false if cut): a run with `detail`
  `failed` or `partly failed` and `url` its run page; a failed restore test, one per database that did not come back,
  with `detail` `restore test failed` and `url` the Restore page.
- **`target`:** a source's Pocket app (`project` `pocket-money` or a name like "Pocket Money" → `money`;
  `pocket-core` → `core`), `box` for host commands (/etc, package lists), else `""`. A job takes its sources'
  target when they all share one, `box` when they mix several (Nightly), and without sources goes by its own name
  ("Pocket Clips (NAS only)" → `clips`) or `""`.
- **Never out:** paths, file names, error messages, summaries or logs, repositories, remotes, people.

## Homepage

```yaml
- Backups:
    href: https://backups.example.com
    icon: https://backups.example.com/favicon.svg
    widget:
      type: customapi
      url: https://backups.example.com/api/v1/widget
      headers: { Authorization: Bearer pbk_… }
      mappings:
        - { field: health, label: Status }
        - { field: last_backup_ago, label: Last backup }
        - { field: stored, label: Stored }
```
