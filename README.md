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
- Plays an episode while it is still downloading. You can jump as far as the
  downloaded part goes; when the player catches up, it waits for more.
- Can be controlled from a phone, see [Remote control](#remote-control).
- Saves details and pictures of listed and downloaded titles for offline use.

The download queue is kept in memory, so a restart empties it. Automatic
downloads are queued again by the next check, manual ones are not.

## Remote control

1. On the web page, press the cast icon at the top. It shows a QR code and the
   same code as six digits.
2. In the Android or iOS app, tap the same icon and scan it, or type the digits.
   The phone's own camera app works too: the code is a `fanime://remote/123456` link.
3. The phone is now a remote: play, pause, position, 10 seconds back or on,
   previous and next episode, skip intro and outro, volume, speed, full screen,
   stop. Tapping a downloaded episode in the app plays it on the web page.

More than one phone can be connected. The phone and the web page must use the
same fanime server. The page keeps its code after a reload. Disconnect, on the
page or on the phone, ends it.

Two browser rules apply. A page that nobody clicked on since it was loaded may
not play sound: it then asks for one click. And only a click can start real full
screen, so the remote makes the video fill the browser window instead.

How it works (`remote.go`): the page listens to `GET /api/remote/screen`
(server-sent events) and reports what it plays with `POST` to the same address.
Phones ask `GET /api/remote/state`, which answers when something changes, and
send `POST /api/remote/command`. Codes are kept in memory only. Anyone on the
network who knows the code can control that page.

## Files

| File | What it is |
|---|---|
| `main.go` | Server, API, download queue and scheduler |
| `remote.go`, `remote_test.go` | The remote control, and its tests |
| `growing.go`, `growing_test.go` | Sends an episode that is still downloading, and its tests |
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

`go build .` needs Go 1.23.4 or newer and nothing else. `go test .` tests the remote
control; the rest has no tests yet.
