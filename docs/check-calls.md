# Check real calls from outside

`relais-load check` places one short audio call to your public address and says
which step failed. Run it on a schedule, from a network that is not the one your
deployment uses. It finds what the server's own health checks cannot see: DNS,
your certificate, the load balancer, the token, blocked UDP and missing media.

`relais-load` is in the [release archive](install.md#download). It has
`check` from release 0.6.0.

**Do not use `check` from release 0.6.0 with a server that offers HTTP/2**, such as an
AWS load balancer. Without `-signaling-cert` it always fails there with
`"step":"create","reason":"no_reply"`, also when calls work. Release 0.6.1 fixes this.

```bash
relais-load check \
  -signaling https://calls.example.org/calls \
  -bearer-token-file /etc/relais-check/token
```

| Flag | Meaning |
| --- | --- |
| `-signaling` | The public calls URL. It must be HTTPS and end in `/calls`. Plain HTTP is accepted only for a loopback address without a token |
| `-bearer-token-file` | File with the [signaling token](connect-an-app.md). There is no flag or variable for the token itself. Make the file readable only by the user that runs the check |
| `-signaling-cert` | PEM file with a pinned server certificate, for a self-signed one. The default is the system's trusted roots |
| `-expect` | What your agent returns; see below |
| `-cold-start` | Waits for a deployment that is off; see [Cold start](#cold-start). In releases after 0.8.0 |

The token goes only to the host and port in `-signaling`. The check follows no
redirect and uses no HTTP proxy. It uses IPv4 and HTTP/1.1 only.

## What your agent returns

| `-expect` | Use it for | A pass means |
| --- | --- | --- |
| `echo` (default) | The default echo agent | At least half of the audio that the check sent came back, decrypted and unchanged. A repeated packet counts once |
| `audio` | An agent that speaks first | At least 10 decrypted audio packets arrived. The check does not judge the length, the sound or the words |
| `connected` | A silent agent, or one that waits for speech | UDP works both ways and encryption is set up with the worker. Media is `not_checked` |

Without `-cold-start`, the check makes one create and does not repeat it. If the
[media host is off](dev/session-store.md#media-host-that-can-be-off), the check
starts it. It fails at `create` if the host needs longer than that one attempt,
which signaling ends after 10 s. A scheduled check therefore also keeps such a
host on for longer.

The check sends audio for 4 s. An agent that echoes 2 s late or later needs
`audio`.

## Cold start

Use `-cold-start` to place one call on a deployment that is off, and to read how long
the caller waited. Leave it out of a scheduled check of a deployment that is always
on: the check would then wait for a deployment that should answer at once.

With the flag, the check does what a [caller must do](api_reference.md#cold-call-fallback).
It repeats the identical create with the same `Relais-Request-ID` while signaling answers
`startup_unavailable` or `pending`, one second after each answer. It also repeats when the
reply to a repeat is lost, because the ID allows at most one call. It does not repeat
when the first create gets no reply: without the ID, a second create could make a second
call. Every other answer ends the attempts.

The ID lives for 60 s, and the check starts no attempt after that. If the deployment
still starts then, the check fails (exit code 1) with `"step":"create","reason":"timeout"` and
the `http_status` of the last answer. The host can still come up later. No call waits
for it.

The result line gets two more fields:

| Field | Meaning |
| --- | --- |
| `create_attempts` | How many times the check tried the create. Absent if it tried none |
| `caller_wait_ms` | Time from the first create request, on an open connection, to the end point below, on this host's monotonic clock. Only when that point was reached and media did not fail |

| `-expect` | End point of `caller_wait_ms` |
| --- | --- |
| `echo` | The first returned packet that the check sent. Other audio before it does not count |
| `audio` | The first decrypted audio packet |
| `connected` | Encryption with the worker is set up. The check does not look at media, so this is not the time to the first sound |

`create` in `ms` then covers all attempts and the pauses between them. A new connection
for a repeat adds its time to `connect` and `certificate`.

## Result

The check prints one line of JSON and exits. The line has no address, token, call
ID or raw error text, so you can keep it in a public log. Do not parse anything
else: `-h` prints usage and no result line, and wrong flags add a fixed line on
standard error. That line never repeats what you typed.

```json
{"version":1,"result":"fail","step":"udp_path","reason":"no_answer","expect":"echo","media":"not_checked","hangup":"done","sent_packets":0,"returned_packets":0,"ms":{"certificate":21,"connect":12,"create":48,"dns":9,"hangup":14,"udp_path":17000}}
```

| Exit code | `result` | Meaning |
| --- | --- | --- |
| 0 | `pass` | The call worked and was ended |
| 1 | `fail` | The call failed at `step` |
| 2 | `error` | The check itself could not work: a flag, a file, this host's network, or a stop signal |
| 3 | `full` | The deployment refuses new calls because it is full (503 `at_capacity`): usually no worker has room, more rarely [another admission limit](api_reference.md) is reached. Calls in progress continue |

| Field | Meaning |
| --- | --- |
| `version` | Version of this contract, now 1. New fields and new `reason` words can arrive without a new version. A changed meaning of a field, step or exit code raises it |
| `step` | The first step that failed. Absent on a pass and on a configuration error |
| `reason` | A fixed word for the cause. Absent on a pass |
| `http_status` | The status that signaling answered, when that is the cause |
| `expect` | The `-expect` value. Absent when the flags are wrong |
| `media` | `ok`, `failed` or `not_checked` |
| `hangup` | `done`, `failed`, `not_needed` (no call was made) or `unknown_call`; see [Hang-up](#hang-up) |
| `sent_packets`, `returned_packets` | Audio packets. The check sends 50 each second. With `echo`, `returned_packets` counts each sent packet that came back, once |
| `ms` | Time in each step that ran, in milliseconds. `first_audio` is the time from the start of sending to the first returned packet |
| `create_attempts`, `caller_wait_ms` | Only with [`-cold-start`](#cold-start) |

| `step` | Limit | What it does | `reason` |
| --- | --- | --- | --- |
| `dns` | 5 s | Finds the name's IPv4 addresses | `not_found`, `timeout`, `failed` |
| `connect` | 5 s | Opens TCP; tries every address | `refused`, `timeout`, `failed` |
| `certificate` | 5 s | TLS and the certificate | `expired` (or not valid yet), `name_mismatch`, `untrusted`, `timeout`, `failed` |
| `create` | 12 s | Creates the call | `unauthorized`, `at_capacity`, `startup_unavailable` (control, or every worker or relay, was not ready), `http_error`, `timeout`, `no_reply`, `bad_answer` |
| `udp_path` | 17 s with `encryption` | UDP to the relay and back | `no_answer` (nothing came back), `stalled` (some answers, no working path) |
| `encryption` | | Encryption with the worker | `stalled` |
| `media` | 5 s | Sends audio and compares what returns | `no_media`, `not_echo`, `too_little` |
| `hangup` | 10 s | Ends the call | `http_error`, `timeout`, `no_reply`, or a `connect` or `certificate` reason |

The limits add up to 59 s, and one deadline covers all the work before the hang-up.
With `-cold-start`, the 12 s apply to each attempt and the total is 119 s.
With exit code 2, `reason` is `flags`,
`signaling_url`, `token_file`, `certificate_file`, `local_network` (this
host has no route or cannot send) or `interrupted`.

One call uses one worker and one relay. A pass says nothing about the others, and
nothing about video, moves or takeover.

## Hang-up

After the check sends the create request, it always tries to end the call: also
after a failed step, a lost reply, a time limit or a stop signal (`SIGINT`,
`SIGTERM`). The hang-up has its own 10 s. When the create reply is late, the check
waits for it inside those 10 s, because only the reply names the call.

`failed` means that signaling did not confirm the hang-up with status 200. `unknown_call` means
that a call may exist, but no reply named it. A `pending` answer means this too. In both cases the worker ends the
call by itself: it stops a call after 30 s without a connectivity check from the
caller (`defaultConsentTimeout` in
[`pkg/mediaworker/ice.go`](../pkg/mediaworker/ice.go)). Until then the call holds
one call slot. If a scheduler kills the check with `SIGKILL`, the same 30 s apply.

## Schedule it

**Read this first:**

- **Scale to zero.** A check is a real call. It wakes a sleeping deployment and
  prevents an idle stop while it lives. If your deployment stops when idle, run
  the check once a day or not at all. The create waits at most 10 s for the wake;
  a slower start gives `startup_unavailable`. [`-cold-start`](#cold-start) waits
  longer.
- **Model cost.** The check starts your agent. If the agent uses a paid model,
  each check costs model time. A check every 5 minutes is 8,640 calls in 30 days.
- **Usage.** Checks have no mark. They count in usage reports and in call metrics
  like calls from your users.
- **Full pool.** A check needs a free call slot for a few seconds. A refused check
  counts like a refused caller. In the AWS template, a check that is refused every
  5 minutes fires `CapacityRefusalsAlarm`
  ([alarms](../deploy/aws/README.md)) 15 to 18 minutes after the first refusal,
  even if no real caller was refused.

### AWS template

The [AWS template](../deploy/aws/README.md#scheduled-test-call) can run this check every
5 minutes and alert you. It is off by default: set `CheckCallURL`. It looks from inside
AWS, so it does not replace a check from another network.

### cron

Cron sends mail when a job prints something. This line prints only when the check
fails, so you get the result line by mail:

```cron
MAILTO=ops@example.org
*/5 * * * * out=$(/usr/local/bin/relais-load check -signaling https://calls.example.org/calls -bearer-token-file /etc/relais-check/token 2>&1) || echo "$out"
```

To let the capacity alarm own a full pool, replace `|| echo "$out"` with
`|| [ $? -eq 3 ] || echo "$out"`. This also silences the other
admission limits.

### GitHub Actions

Store the token as the repository secret `RELAIS_CHECK_TOKEN`. GitHub can mail
a failed scheduled run to the person who last changed the schedule, but only if
that person's notification settings allow mail for Actions. Someone who disables
and enables the workflow again can become that person. GitHub can also
delay or drop scheduled runs, and it disables them in a public repository after
60 days without activity, so do not make this your only alert.

```yaml
name: Check calls
on:
  schedule:
    - cron: '*/30 * * * *'
  workflow_dispatch:
permissions: {}
concurrency: check-calls
jobs:
  check:
    runs-on: ubuntu-latest
    timeout-minutes: 5
    env:
      VERSION: X.Y.Z # a release newer than 0.6.0
    steps:
      - name: Download
        run: |
          archive="relais_${VERSION}_linux_amd64"
          url="https://github.com/relaishq/relais/releases/download/v${VERSION}"
          curl -fsSLO "$url/$archive.tar.gz"
          curl -fsSLO "$url/checksums.txt"
          sha256sum -c --ignore-missing checksums.txt
          tar -xzf "$archive.tar.gz" --strip-components=1 "$archive/relais-load"
      - name: Check
        env:
          TOKEN: ${{ secrets.RELAIS_CHECK_TOKEN }}
        run: |
          umask 077
          printf '%s' "$TOKEN" > "$RUNNER_TEMP/token"
          ./relais-load check \
            -signaling https://calls.example.org/calls \
            -bearer-token-file "$RUNNER_TEMP/token"
```

The signaling token can create and end calls. Give the check its own repository
if many people can change workflows in yours.
