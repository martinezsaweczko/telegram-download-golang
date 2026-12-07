# tgspike

Throwaway spike, run once by hand with the owner's real Telegram user
account. It checks login and session reuse, listing a public channel's
documents, one hash-verified download, throughput, and how content-protected
channels behave. It is not part of the service and imports gotd directly.

## Run

Each command loads `.env` in a subshell, so the secrets do not stay in your
shell.

```sh
cp .env.example .env            # fill in TG_API_ID, TG_API_HASH, TG_PHONE
go build -o build/tgspike ./cmd/tgspike

# 1. First run: logs in (code from stdin, 2FA password without echo) and lists PDFs.
( set -a; . ./.env; set +a; ./build/tgspike -channel @somechannel )

# 2. Second run: must reuse the session ("Session reused: yes", no code asked).
( set -a; . ./.env; set +a; ./build/tgspike -channel @somechannel -limit 5 )

# 3. Download one listed message and measure throughput; repeat with -threads 4
#    (delete the downloaded file first, existing files are never overwritten).
( set -a; . ./.env; set +a; ./build/tgspike -channel @somechannel -download 1234 -threads 1 )

# 4. A channel with content protection: must report it, list and download nothing.
( set -a; . ./.env; set +a; ./build/tgspike -channel @protectedchannel )
```

Run `./build/tgspike -h` for all flags.

## Notes

- `-mime ""` lists everything Telegram's document search filter returns:
  files sent as documents. It excludes video, audio and voice messages, which
  Telegram files under other filters.
- Rate limits: flood waits are honored on every request. Metadata requests
  (resolve, search, getMessages) are limited to 1 per 500ms with burst 3.
  File parts are not rate limited, only bounded by `-threads` (max 4), so the
  measured throughput is real. Downloads always go through the FileDC pool of
  the document's DC, as the service will.
- Downloads larger than `-max-bytes` (default 2 GiB) or that would leave less
  than 64 MiB free are refused before anything is written.
- The session is written to `session/tgspike.session` (mode 0600, directory
  0700). It is a credential for the whole account: never share or commit it.
  Delete it to force a fresh login. Do not run two copies at once.
- Files land in `downloads/` as `<channelID>_<messageID>_<sanitized name>`.
  Data is written to a hidden `.tgspike.<random>.tmp` file in the same
  directory, fsynced, checked against the document size and server hashes,
  then hard-linked into place (never overwriting) and the temp name removed.
  A failed, unverified or interrupted download leaves nothing behind. Temp
  files left by a crash are removed at the next start, which reports how
  many.
- Only public channels, by username or `https://t.me/<username>` link. The
  tool never joins a channel and never creates an account.
- Ctrl-C cancels cleanly; a second Ctrl-C kills the process. The final
  summary block is what to report back.
