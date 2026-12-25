# fanime

A small Go web app for the home network: browse anime, download episodes and
watch them in the browser. Open [fanime](http://mf-asus.local:3002/).

It has a native Android app, `../fanime-android`
([repo](https://github.com/hifebriansyah/fanime-android)), and a native iOS app, `../fanime-ios`
([repo](https://github.com/hifebriansyah/fanime-ios)). A change here usually needs the
same change in both (see `AGENTS.md`).

There is no login, and it listens on every network interface. Keep it on a
trusted network.

## What it does

- Three tabs: List (an AniList account plus titles added by hand), Today and
  Week for the top titles. Search and details also come from AniList.
- Downloads episodes one at a time as MP4 from the providers in
  `providers.go`, tried in order. Interrupted files resume. The speed can be
  limited in the settings.
- Downloads automatically every 30 minutes by default: up to the latest 30
  episodes of titles in the list that are still airing, and episode 1 of the top
  and trending titles. Turn it off in the settings.
- Rejects the "watch on our site" clip AnimeHeaven sometimes sends instead of an
  episode: the download shows as failed, and automatic downloads skip that
  episode until fanime restarts.
- Keeps a history of the last 500 finished or failed downloads.
- Plays downloaded episodes, with opening and ending times from AniSkip.
- Saves details and pictures of listed and downloaded titles for offline use.

The download queue is kept in memory, so a restart empties it. Automatic
downloads are queued again by the next check, manual ones are not.

## Files

| File | What it is |
|---|---|
| `main.go` | Server, API, download queue and scheduler |
| `providers.go` | Finds the MP4 of an episode at each provider |
| `placeholder.go` | Recognises the placeholder clip by size and SHA-256 |
| `index.html`, `logo.png` | The web page, built into the binary |
| `fanime.service` | The systemd user service |
| `deploy.sh` | Pull, build and restart on mf-asus |

On mf-asus, `~/fanime` is a git checkout of `main` and the binary is
`~/.local/bin/fanime`. Settings and caches are the `fanime-*` files in
`~/.config/seanime`, and the settings file says where episodes are saved
(`libraryDir`). These paths and port 3002 are constants at the top of `main.go`.

Episodes are saved in `~/fanime/downloads`, inside the checkout but ignored by
git. Never run `git clean -x` there: it would delete them.

## Deploy

Push to `main`, then run the script on mf-asus:

```sh
ssh mf@192.168.0.42 '~/fanime/deploy.sh'
```

It pulls only the latest commit of `main`, builds it there and restarts the
service. It stops if a download is running or queued, unless you add `--force`.
If the new build does not answer, it puts the previous binary back. Do not edit
files in `~/fanime`: the script refuses to run over local changes.

Logs: `journalctl --user -u fanime -n 50`

## Build

`go build .` needs Go 1.23.4 or newer and nothing else. There are no tests yet.
