# Small AWS template

[small.yaml](small.yaml) is a CloudFormation template for a deployment that is idle
most of the time. A small ingress host is always on. The media host is off while
nobody calls: the first call starts it, and it powers itself off after the last one.
Use the [AWS preview template](../aws/README.md) when calls must start at once.

**Hosted behavior: NOT-RUN.** Nobody has created this stack in an AWS account.
CI boots both hosts of the template on one Linux machine with real systemd units,
stand-ins for the cloud and a self-signed certificate
([rehearsal.sh](tests/rehearsal.sh)). The boot time of a real
media host is not measured, so it is not known that a first call succeeds.

## What it creates

| Host | Runs | State |
|---|---|---|
| Ingress | Signaling on port 443 with a public certificate, activation, control, one Valkey server, the start of the media host | Always on |
| Media | Two relay members, two workers with the `echo` agent, the idle programs of [`deploy/local`](../local) | Off while nobody calls |

One new VPC with one public subnet holds both hosts. There is no NAT gateway, load
balancer, web firewall or managed store. The security groups open TCP 443 on the
ingress host and UDP 24780 on the media host. All other ports are open only between
the two hosts.

These resources stay, and AWS bills them, **with zero calls**:

- the ingress instance and its 16 GiB encrypted disk
- the 16 GiB encrypted disk of the media host
- two public IPv4 addresses, also while the media host is off
- two secrets in Secrets Manager

After the last call the media host stays on, and is billed, for a 60 s quiet interval
and 10 more minutes. The checks in between can add about 3 minutes. A call in that
time does not wait for a boot.

## Create a stack

1. Choose a release newer than v0.8.0. Older ones lack the programs that this
   template starts, and signaling needs the `-acme-domain` flag. The template
   refuses an older number, and each host checks the programs before it starts any.
   No such release exists yet.
2. Verify the SHA-256 of that release's Linux archive for your architecture, and
   select a reviewed standard AL2023 AMI for the same architecture. It must be release
   2023.6.20250203 or later: an older one has no Valkey package.
3. Create the stack with `--capabilities CAPABILITY_IAM` and the parameters
   `ReleaseVersion`, `ArchiveSHA256`, `ImageId` and `DomainName`. The default is
   arm64. For x86_64, add `Architecture=x86_64`. With `DomainName` you accept the terms
   of the certificate authority, Let's Encrypt.
4. Point the A record of `DomainName` at the output `IngressAddress`. Signaling can
   get its certificate only after that.
5. Read the bearer token from the secret in the output `SignalTokenSecret`, and
   place a call at the output `CallsUrl`. [`relais-load check`](../../docs/check-calls.md)
   makes one attempt, so the first one can fail while the media host boots.

## The first call waits

A call after an idle time waits for the start of the media host. Until then the
caller gets 503. It must repeat the identical create with the same
`Relais-Request-ID` until it gets another status. The ID expires after 60 s. See
[caller during a boot](../../docs/dev/session-store.md#media-host-that-can-be-off).

## Permissions

- One program requests the start of the media host. The role of the ingress host may
  start only that instance, and may read both secrets. No role may stop an instance.
- Every other Relais service is refused the instance metadata service, which hands
  out the credentials of the role.
- Every program has its own store user. The relay and the workers run as different
  Linux users.

## Limits

- **One of each.** There is one ingress host, one store and one media host, in one
  availability zone. While the ingress host is down, no call can start. If the media
  host fails, its calls end and it starts again. If one worker crashes, the other one
  on the same host takes over its calls, within the
  [guarantees of a takeover](../../docs/guarantees.md).
- **A lost ingress disk loses the store**, the certificate and all call state. There
  is no backup. **A new media disk** needs the repair of a
  [lost relay list](../../docs/dev/session-store.md#a-lost-relay-list), and these hosts
  have no shell access. In both cases create a new stack and move the DNS record.
- **No update in place.** The first boot installs the release, the packages and the
  settings. Later boots use only the disk. A changed parameter does not reach a
  running host, and a change that replaces an instance can fail, because the old one
  still holds the fixed network interface. For another release, image or secret, create a new stack.
- **No security updates by themselves.** The hosts keep the package versions of the
  image. The ingress host is open to the internet, so create a new stack from a newer
  image regularly, and when a fix is urgent.
- **No spending limit.** Everybody who has the bearer token can start calls, keep the
  media host on and cause paid traffic. The template sets no limit for calls or
  connections. Without the token nobody can start the media host, but many
  connections can load the ingress host, and burstable instance types bill CPU time
  above their baseline. Set a budget alarm in your account.
- **A store that is down keeps the media host on.** It powers off only after a
  successful read that nobody calls.
- **Trust between the hosts.** Store connections and private HTTP are not encrypted
  inside the VPC, and private HTTP has no login. The security groups allow only the
  two hosts. A program that is taken over on the media host can start and end calls
  without the bearer token.
- **Move the DNS record before you delete a stack.** Someone else can get the released
  address, then a certificate for your name, and then the tokens of your callers.
- Alarms, custom workers and model secrets are not part of this template.

`FailureReport` sets [failure reports](../aws/README.md#failure-reporting) to `log` or
`off`. The default does what the release does by itself.

## Change the template

The template embeds copies of its files. Edit the source, then refresh and check:

```bash
python3 deploy/aws-small/tests/sync-files.py --write
python3 deploy/aws-small/tests/policy.py
deploy/aws-small/tests/check-release-test.sh
```

The Python tools need the packages in `deploy/aws/tests/requirements.txt`.
`TestSmallAWSTemplateStoreUsers` in `cmd/relais-signal` runs every program with its
own store user from [store.conf](boot/store.conf). `rehearsal.sh` changes the machine
that it runs on, so use it only on a disposable one.
