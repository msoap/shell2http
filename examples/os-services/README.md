# Run shell2http as a service, on demand

Examples for systemd (Linux), launchd (macOS) and inetd/xinetd. Run the commands below from this directory.

The OS opens the port and starts shell2http on the first connection. shell2http serves all connections like a usual server
and exits when there are no requests for some time. The OS keeps the port open, so new connections are not lost, they start it again.

Two options are used for this:

  * `-inetd` - accept connections from the listening socket on STDIN, `-host` and `-port` are ignored
  * `-idle-timeout=N` - exit after N seconds without requests. A running command, a stream and an open WebSocket are not idle.
    Without this option the server is started on demand and stays running

## With or without sudo

An ordinary user can create a service without sudo, both on Linux and macOS:

|                  | systemd user service | launchd user agent | system service | inetd / xinetd |
|------------------|----------------------|--------------------|----------------|----------------|
| sudo             | no                   | no                 | yes            | yes            |
| Commands run as  | you                  | you                | the user from the config | the user from the config |
| Works            | while you are logged in, or from boot with lingering | while you are logged in to the desktop | from boot | from boot |
| Ports below 1024 | no                   | not tested         | yes            | yes            |

A user service runs commands with all your rights, and other users of the same computer can connect to `127.0.0.1` too.
Setup a password by `-basic-auth`, or by the `SH_BASIC_AUTH` environment variable, which is not visible in the process list.

## systemd, user service

Files: [shell2http.socket](systemd/user/shell2http.socket), [shell2http.service](systemd/user/shell2http.service)

```sh
mkdir -p ~/.config/systemd/user
cp systemd/user/shell2http.* ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now shell2http.socket

curl http://127.0.0.1:8080/date
journalctl --user -u shell2http

# optional: start at boot and keep working after logout
loginctl enable-linger
```

Remove:

```sh
systemctl --user disable --now shell2http.socket
systemctl --user stop shell2http.service
rm ~/.config/systemd/user/shell2http.{socket,service}
systemctl --user daemon-reload
```

## systemd, system service

Listens on port 80, but shell2http and its commands don't run as root.

Files: [shell2http.socket](systemd/system/shell2http.socket), [shell2http.service](systemd/system/shell2http.service)

```sh
sudo cp systemd/system/shell2http.* /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now shell2http.socket

curl http://127.0.0.1/date
sudo journalctl -u shell2http
```

Remove:

```sh
sudo systemctl disable --now shell2http.socket
sudo systemctl stop shell2http.service
sudo rm /etc/systemd/system/shell2http.{socket,service}
sudo systemctl daemon-reload
```

Notes for both systemd variants:

  * enable the socket, not the service
  * don't use `Restart=always`, it starts the server again after each exit
  * systemd replaces `%` and `${VAR}` in `ExecStart`: write `%%` and `$${VAR}`, or put the command into a script
  * after changes in the service file: `systemctl daemon-reload`, the changes are used from the next start
  * if the service can't start (eg: a wrong option), systemd closes the port after several attempts. Fix the file and run
    (with `--user` for a user service):

    ```sh
    systemctl daemon-reload
    systemctl reset-failed shell2http.socket shell2http.service
    systemctl restart shell2http.socket
    ```

## launchd, user agent

File: [local.shell2http.plist](launchd/local.shell2http.plist)

```sh
mkdir -p ~/Library/LaunchAgents
sed "s/USERNAME/$USER/" launchd/local.shell2http.plist > ~/Library/LaunchAgents/local.shell2http.plist
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/local.shell2http.plist

curl http://127.0.0.1:8080/date
tail ~/Library/Logs/shell2http.log
```

Remove:

```sh
launchctl bootout gui/$(id -u)/local.shell2http
rm ~/Library/LaunchAgents/local.shell2http.plist
```

After changes in the file run `bootout` and `bootstrap` again.

Notes:

  * use an IP address and `SockFamily`, not `localhost`: it opens two sockets (IPv4 and IPv6), but shell2http gets only one of them,
    requests to the other one wait until the server exits
  * don't use `KeepAlive`, the server would not be started on demand

### System daemon

The same file with some changes, this variant is not tested:

  * change `StandardErrorPath` to `/Library/Logs/shell2http.log`
  * add the user, otherwise commands run as root: `<key>UserName</key><string>nobody</string>`

```sh
sudo cp local.shell2http.plist /Library/LaunchDaemons/
sudo chown root:wheel /Library/LaunchDaemons/local.shell2http.plist
sudo launchctl bootstrap system /Library/LaunchDaemons/local.shell2http.plist
# remove:
sudo launchctl bootout system/local.shell2http
```

## inetd and xinetd

Files: [inetd.conf](inetd/inetd.conf), [xinetd.conf](inetd/xinetd.conf)

```sh
# the directory for the log, the user is the same as in the config
sudo install -d -o nobody /var/log/shell2http

# inetd
sudo sh -c 'cat inetd/inetd.conf >> /etc/inetd.conf'
sudo systemctl restart inetd

# or xinetd
sudo cp inetd/xinetd.conf /etc/xinetd.d/shell2http
sudo systemctl restart xinetd

curl http://127.0.0.1:8080/date
```

To remove, delete the line or the file, and restart the service.

Notes:

  * the mode must be `wait`, with `nowait` the server gets a connection instead of the listening socket
  * inetd can start the server without `PATH`, so `-shell=/bin/sh` has the full path
  * arguments are split by spaces, so put commands with spaces into a script: `/path /usr/local/bin/script.sh`
  * stop the running shell2http before a restart of inetd, otherwise the port is still in use
  * without `-log` there are no logs, because STDERR is the socket

## Logs in a separate file

By default the examples write logs to the journal (systemd) or to `~/Library/Logs/shell2http.log` (launchd).

`-log=/path/to/file` works everywhere. The directory must exist and the user of the service must be able to write to it.
Only this user can read the file (mode `0600`): the log has the requests with their URLs and STDERR of the commands.

**systemd, system service**: use the commented lines in [shell2http.service](systemd/system/shell2http.service).
`LogsDirectory=shell2http` creates `/var/log/shell2http` with the right owner, also with `DynamicUser=yes`:

```ini
ExecStart=/usr/bin/shell2http -inetd -idle-timeout=300 -log=/var/log/shell2http/shell2http.log /date date
LogsDirectory=shell2http
```

**systemd, user service**: use the commented line in [shell2http.service](systemd/user/shell2http.service),
and create the directory: `mkdir -p ~/.local/state/shell2http`

Errors on start (eg: a wrong option) are still in the journal.

**systemd without `-log`**: replace `StandardError=journal` with `StandardError=append:/path/to/file`.
Then errors on start are in the file too, but it can be read by all users. If the directory doesn't exist, the service doesn't start.

**launchd**: change `StandardErrorPath`, or add `<string>-log=/path/to/file</string>` to `ProgramArguments`.

**Rotation**: shell2http opens the log only on start, so logrotate needs `copytruncate`:

```
# /etc/logrotate.d/shell2http
/var/log/shell2http/shell2http.log {
    weekly
    rotate 4
    compress
    missingok
    notifempty
    copytruncate
}
```

If you keep logs in the journal, add `-no-log-timestamp`, the journal has its own timestamps.

## Things to know

  * without `StandardError`, `StandardErrorPath` and `-log` there can be no logs at all: STDERR is the socket
  * the memory cache (`-cache`) is lost when the server exits
  * background processes (`/run 'some_command >/dev/null 2>&1 & echo started'`) are killed by systemd when the server exits,
    `KillMode=process` in the service file prevents this, but it's not recommended by the systemd documentation.
    launchd kills them too, unless `AbandonProcessGroup` is set, as in the example. Remove this key if you want them to be killed
