---
name: deploy
description: Build/deploy/rollback/inspect dansal instances (dev/test/prod/nl): make build, sudo make deploy INSTANCE=, rollback, list, deploy-nginx, verifying a deploy, checking which version runs. Use only when the user asks to build/deploy/rollback/restart or asks what version is deployed.
---

# Build & deploy

POLICY (CLAUDE.md, restated because it's the #1 mistake)
- Build/deploy ONLY when the current message asks. Default instance `dev`; other instances only when named.
- Always all binaries: `make build` then `sudo make deploy INSTANCE=<i>`. Never hand-install `go build` output (#147).

COMMANDS
```bash
go version                         # >= go.mod's `go` line (currently 1.27.x); newer is fine (toolchain switching)
make build                         # as user; builds cmd/{dansal,dansal_web,dansal_admin,dansal_webmin,dansal_doc}
sudo -n make deploy INSTANCE=dev   # root; installs units, wiki, binaries, restarts
sudo -n make list INSTANCE=dev
sudo -n make rollback INSTANCE=dev [VERSION=<v>]   # VERSION → ROLLBACK_VERSION; omitted = previous; to a version before #2432: see below
sudo -n make deploy-nginx INSTANCE=<i>             # vhost + 00-dansal-log-formats.conf; deploy-full = deploy + deploy-nginx
make check-config                  # packaging configs vs live /etc
```
- `sudo -n` works non-interactively on this host. If sudo prompts ("a terminal is required"), hand the command to the user (`! sudo make deploy INSTANCE=dev`) and continue other work.
- Rollback across #2432 (link tokens stored as hashes): suggestion/board/booking/verification links sent before stop working in the old binary; tell the user first. They work again after upgrading.
- After a deploy check the API log for `retried at the next start` (a migration failed and is not marked, #2415).
- Auto-mode may block prod changes (deploy, nginx reload, /etc edits) as "Production Deploy": don't retry or work around; give the user the exact command.
- `go` missing: user-local tarball from go.dev/dl (sha256 from `?mode=json&include=all`) into `~/goX/`, add to PATH. No root needed.

LAYOUT
- Binaries: `/usr/lib/dansal/<i>/bin/<name>.<git-describe>` symlinked from `/usr/lib/dansal/<i>/<name>`; last 5 versions kept (`scripts/deploy-instance`); DB+config snapshotted per version (`calendar.db.<version>`).
- Running version: `readlink /usr/lib/dansal/<i>/dansal-web` → `…-g<sha>`; is commit X live: `git merge-base --is-ancestor X <sha> && echo yes`.
- API DB `/var/lib/dansal/<i>/calendar.db`; web DB `/var/lib/dansal-web/<i>/web.db`; configs `/etc/dansal/<i>/{config,web,webmin}.yaml` (not touched by deploy).
- Units: `dansal@ dansal-web@ dansal-webmin@ dansal-doc@`; timers `dansal-fetch@ dansal-backup@ dansal-mailcheck@ dansal-prune-images@ dansal-vacuum@ dansal-crl@` (CRL renewal); path unit `dansal-crl-reload@` reloads nginx when crl.pem changes (enabled by `deploy-nginx-webmin` once the CRL exists).
- `VERSION` = `git describe --tags --always --dirty` (uncommitted changes → `-dirty`).

VERIFY AFTER DEPLOY
- `sudo -n journalctl -u dansal@<i> -u dansal-web@<i> --since "10 min ago" --no-pager` — look for `migrate…:`, `_chk already exists`, `no such column`, `no such table`.
- `systemctl status dansal@<i> dansal-web@<i> dansal-webmin@<i> --no-pager`.
- DB reads: `sudo -n sqlite3 -readonly <db> "…"`; experiments only on a copy in the scratchpad.
- `localhost:8080` and the public dev domain may be different instances/DBs — confirm which before concluding.
- Schema change going to prod: run the db-migration skill's smoke test first.
- First-time instance: `sudo scripts/install-instance` (interactive).

FEDERATION SMOKE TEST (#1950; after a deploy touching ActivityPub/delivery)
- Discovery/transport headers (#2245–#2259), no account needed; D = the instance's public domain:
  `curl -sI https://D/nodeinfo/2.1 | grep -iE 'access-control|cache-control'` → `*`, `max-age=1800`;
  `curl -s https://D/nodeinfo/2.1 | jq '.software,.metadata.nodeName'` → version without `v`, homepage = repo, site name;
  `curl -sI -H 'Accept: application/activity+json' https://D/org/relay | grep -i vary` → contains `Accept`;
  `curl -sI https://D/inbox` → `405` + `Allow: POST`;
  `curl -sI https://D/org/relay/outbox` (unsigned, authorized fetch on) → `401` + `WWW-Authenticate: Signature …`.
  e2e `activitypub.spec.ts` "discovery headers…" asserts the same.
- Delivery health without Mastodon: `journalctl -u dansal-web@<i> | grep 'delivery: '` — one line per poll cycle with attempts, e.g. `delivery: 5 sent, 1 failed (Announce 2, Create 4)`. Per host/type/outcome for 30 days: `sudo -n sqlite3 -readonly /var/lib/dansal-web/<i>/web.db "SELECT * FROM delivery_stats ORDER BY day DESC, count DESC LIMIT 30"`; webmin Bot & Traffic Stats → Fediverse shows the 7-day summary and failing hosts.
- End to end (needs the user's test Mastodon account, e.g. on talk.balfolk.social, following the relay and one org on that instance; ask them, don't create accounts):
  1. Publish a test event for that org on the instance (the user, or via the API with their token).
  2. Within a poll cycle or two: the org's account shows it as a post, the relay as a boost; `delivery: … sent (Announce …, Create …)` in the journal.
  3. Access log: the receiver fetches `GET /events/<N>` with 200 (a boost whose Note fetch 404s is dropped — that was #1947).
  4. Edit the event → Update arrives (post changes). Then delete the test event.
- 2xx deliveries but nothing on Mastodon → the receiver accepted then dropped it (shape problem, like #1947): check what it fetched in the access log.
