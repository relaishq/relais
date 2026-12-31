# Small AWS template

[small.yaml](small.yaml) is a CloudFormation template for a deployment that is idle
most of the time. A small ingress host is always on. The media host is off while
nobody calls: the first call starts it, and it powers itself off after the last one.
Use the [AWS preview template](../aws/README.md) when calls must start at once.

**Hosted behavior: NOT-RUN.** Nobody has created this stack in an AWS account.
CI boots both hosts of the template on one Linux machine with real systemd units,
stand-ins for the cloud and a self-signed certificate
([rehearsal.sh](tests/rehearsal.sh)). The boot time of a real
media host is not measured, so it is not known that a first call succeeds. A mail from
the alerts, a model bridge, a Session Manager shell, and the maintenance and deletion steps
below are also NOT-RUN on AWS.

## What it creates

| Host | Runs | State |
|---|---|---|
| Ingress | Signaling on port 443 with a public certificate, activation, control, one Valkey server, the start of the media host, the [alerts](#alerts) | Always on |
| Media | Two relay members, two workers with the `echo` agent or [your own](#custom-worker), the idle programs of [`deploy/local`](../local) | Off while nobody calls |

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
   v0.9.0 is the first such release. The [cold carrier](#cold-carrier) needs v0.10.0 or
   later.
2. Verify the SHA-256 of that release's Linux archive for your architecture, and
   select a reviewed standard AL2023 AMI for the same architecture. It must be release
   2023.6.20250203 or later: an older one has no Valkey package.
3. Choose the optional parameters in the table below. **A host reads them only at its
   first boot**, so a later stack update does not change a running host.
4. Create the stack. The template is larger than the 51,200 bytes that CloudFormation
   accepts in a request. Upload the file in the CloudFormation console, or let the
   command below put it in a private S3 bucket of yours. With `DomainName` you accept
   the terms of the certificate authority, Let's Encrypt.

   ```bash
   aws cloudformation deploy --stack-name relais --template-file deploy/aws-small/small.yaml \
     --s3-bucket YOUR_BUCKET --capabilities CAPABILITY_IAM --parameter-overrides \
     ReleaseVersion=VERSION ArchiveSHA256=DIGEST ImageId=AMI DomainName=calls.example.org \
     AlertEmail=you@example.org
   ```
5. **DNS record.** Point the A record of `DomainName` at the output `IngressAddress`.
   Signaling can get its certificate only after that.
6. **Mail.** If you set `AlertEmail`, open the confirmation link that AWS sends to you. AWS
   does not repeat a message from before that. Then choose **Publish message** for the
   topic in the SNS console, and check that the mail arrives.
7. **Test call.** Read the bearer token from the secret in the output
   `SignalTokenSecret`, and place a call at the output `CallsUrl`.
   [`relais-load check -cold-start`](../../docs/check-calls.md#cold-start) repeats
   the call for up to 60 s while the media host boots, and reports how long the caller waited. If it does not pass
   within 5 minutes, read [the first alert](#alerts). For another agent than `echo`, choose
   the right [`-expect`](../../docs/check-calls.md#what-your-agent-returns), or the check
   fails although the call works. A test call can cost money at your model provider.

| Parameter | Default | Meaning |
|---|---|---|
| `Architecture` | `arm64` | Use `x86_64` for Intel hosts |
| `IngressInstanceType`, `MediaInstanceType` | By architecture | The two instance types |
| `WorkerArtifactURL`, `WorkerArtifactSHA256`, `WorkerAgent`, `WorkerSecretArn` | The `echo` agent of the release | [Your own worker](#custom-worker) |
| `AlertEmail` or `AlertTopicArn` | Empty: no alerts | [Alerts by mail](#alerts) |
| `CarrierSecretArn`, `CarrierServer` | Empty: off | Experimental: the first call starts on a TURN server and [does not wait for the boot](#cold-carrier) |
| `EnableSessionManager` | `false` | `true` permits a [shell](#shell-access) on both hosts |
| `FailureReport` | `release` | `log` or `off` changes [failure reports](../aws/README.md#failure-reporting). The default does what the release does by itself |

## The first call waits

A call after an idle time waits for the start of the media host. Until then the
caller gets 503. It must repeat the identical create with the same
`Relais-Request-ID` until it gets another status. The ID expires after 60 s. See
[caller during a boot](../../docs/dev/session-store.md#media-host-that-can-be-off).

## Cold carrier

**Experimental, off by default, and NOT-RUN on AWS.** With it, a caller does not wait for
the media host. The ingress host starts a small worker for the call at once. Caller and
worker meet on a TURN server, a public service that forwards media. When the media host is
up, the call moves there, and the small worker ends.

**Turn it on**

1. Get a TURN key. Example: in the Cloudflare dashboard, open **Realtime**, then **TURN
   Server**, and create a key. Cloudflare shows its secret only once. Check their terms:
   they must allow your use. The media of the first seconds passes through this provider,
   and it can bill the traffic.
2. Create a secret in Secrets Manager, in the region of the stack, with exactly this JSON:

   ```json
   {"CF_TURN_KEY_ID": "KEY_ID", "CF_TURN_API_TOKEN": "SECRET"}
   ```
   Use the default encryption key `aws/secretsmanager`. The stack cannot read a secret
   under your own KMS key. Do not use the secret of your worker here.
3. Create the stack with the ARN of that secret in `CarrierSecretArn`.

The secret stays yours. The stack does not delete it, and AWS bills it until you do.

For a TURN server of your own, set `CarrierServer` to its IPv4 address. It must listen on
UDP port 3478 and take credentials from a shared secret, as coturn does with
`use-auth-secret`. The JSON is then `{"RELAIS_TURN_SHARED_SECRET": "SECRET"}`. With other
names in the JSON, or the names of both kinds, the ingress host refuses to start and the
stack is not created.

**Which calls use it.** The caller must ask for it, and must have a public IPv4 address
or a NAT: see [cold call fallback](../../docs/api_reference.md#cold-call-fallback).
`relais-load check` does not ask. All these calls still [wait for the media host](#the-first-call-waits):

- a call that does not ask for the carrier
- a fifth call while four calls are on it
- a call for which the provider refuses the key or does not answer
- the first call of a new stack with another agent than `echo`: control must first learn
  which agent the media host runs
- **every call to a [model bridge](../aws/README.md#run-a-model-bridge-worker) or to a
  remote or Python agent.** They do not run on the carrier. Leave `CarrierSecretArn` empty
  for them, because your model key would be on the ingress host without use.

**When the caller cannot reach the TURN server.** The call ends with the reason
`cold_path_unreachable`. The caller must then make a new call: a new offer, a new request ID and the header
`Relais-Cold-Carrier: off`. The new call waits for the media host. The
[API reference](../../docs/api_reference.md#cold-call-fallback) has the steps.

A Go agent in [your own worker](#custom-worker) can use the carrier. The ingress host then
installs the same program and gives it the same agent name and model settings. Build it
from the same Relais release as `ReleaseVersion`.

**The risk.** A program that reads media from the internet now runs on the host that is
always on, beside control and the store. It has its own Linux user and store user, and
memory limits. It cannot read the TURN key, the bearer token or the cloud credentials of the
host. If someone takes it over, it can still read call state and the settings of your
agent, also a model key, use the private HTTP of control, and open connections to the
internet. These limits make an attack harder. They are not a separate machine.

**Limits**

- A call can use 192 MiB of memory at most. The four calls share 640 MiB. When all four
  are big, a call can end below 192 MiB. `echo` needs less. Measure your own agent.
- A call ends if its small worker fails while the call still uses the TURN server. It also ends if the media host is
  not up 14 minutes after the start.
- To change the TURN key, change the secret, open a [shell](#shell-access) on the ingress
  host and run `sudo python3 /opt/relais/boot/prepare.py`. Control uses it from its next
  start, after an idle stop. Without a shell, create a new stack.

[ADR 0018](../../docs/adr/0018-turn-cold-carrier.md) has the design.

## Alerts

With `AlertEmail` or `AlertTopicArn`, a small program on the ingress host checks two
states once a minute. It sends one message when a state has lasted too long, and one
when it ends. It uses no metric and no alarm, so it makes no cloud request while
nothing is wrong.

| State | Meaning | Message after | What to do |
|---|---|---|---|
| `media-host-not-ready` | A call wants the media host, but the relay or both workers do not accept connections | 5 minutes | If `relay=none`, look at the media instance in the EC2 console: is it on, and was a start refused, for example by a quota or missing capacity? Otherwise a program does not start. Suspect your worker first. With a [shell](#shell-access), read `journalctl -u 'relais-*'` on the media host |
| `media-host-unused` | The media host is on and is billed, but no call starts, runs or ends | 30 minutes | If you hold the host on for maintenance, end the hold. Otherwise stop new calls in your application, make sure that no call runs, and stop the instance in the EC2 console; the next call starts it again. If it comes back without a call, an idle stop is not finished: read the `relais-*` journals on both hosts |

**Why these times.** A caller gives up after 60 s. A media host that was just told to
stop can need 90 s to stop, and only then it can boot. Five minutes is twice that. A
normal idle stop ends about 14 minutes after the last call, and 30 minutes is twice
that. Add up to 2 minutes for the next check.

A message holds only the name of the state and numbers: `seconds`, `relay` and
`workers` (`accepted` or `refused`: the host is on; `none`: no answer, as from a host
that is off) and `calls` (`unknown`: the store did not answer). It does not name the stack, so use one topic for each stack.
Your own topic must be in the same region. A topic that is encrypted with your own KMS
key does not work, because the host has no permission for that key.

If the program fails, calls do not notice it. It writes a line with `relais-alerts:`
to its journal and tries again a minute later. A message can come twice.

**What the alerts cannot see:**

- **The ingress host is down**, or its network or AWS access. Then nobody sends a
  message. Let a monitor outside AWS request `https://YOUR_NAME/health`. It answers 200
  while calls work and while the deployment is idle. It answers 503 before the first call, so
  start the monitor after your test call. It can answer 503 during a cold start, so let the
  monitor wait 5 minutes. The request starts no host.
- **A store that does not answer.** It keeps the media host on, but calls may run, so there
  is no message that nobody calls. The outside monitor gets 503.
- **A boot that takes between 60 s and 5 minutes.** The call that waits for it fails.
- **Calls that fail although the relay and a worker accept connections**, for example
  because of the certificate, control or a wrong model key.
- **A call that never ends.** It keeps the media host on, and the host counts as used.
- **A failure of creation.** CloudFormation shows that one.

The template has no EC2 status check alarm for the ingress host. CloudWatch can bill an
alarm for each month, also while nobody calls, and that alarm does not see a program
that stopped. The outside monitor sees both.

## Custom worker

Build and publish a worker as the
[guide of the preview template](../aws/README.md#deploy-a-custom-go-worker) says, and
create the stack with `WorkerArtifactURL`, `WorkerArtifactSHA256` and `WorkerAgent`. For
a [model bridge](../aws/README.md#run-a-model-bridge-worker), also create the secret that
it describes and set `WorkerSecretArn`. The parameters, the names in the secret and the
refused values are the same. The media host can open only TCP 443 to the internet too.

These points differ:

- **Checks at creation.** The first boot of the media host downloads the executable,
  checks its SHA-256 and checks that it has the flags that this template uses. On a
  failure the stack is not created. There is no test call at that time, because the
  store and control do not exist yet. **So place a test call after creation.** An agent
  name that your worker does not register, or a model setting that it refuses, shows only then:
  the workers start again and again, and calls fail.
- **The installation starts your program as root**, with `-h`, to read its flags. With the
  [cold carrier](#cold-carrier) it does so on both hosts. So use only a program that you
  trust. Later it runs as its own user.
- **The secret stays on the disk.** Only the role of the media host can read that one
  secret, and only the settings files of the two workers get its values
  (`/etc/relais/workers`, root, mode 0600, on the encrypted disk). A later boot uses
  these files and needs neither the URL nor the secret. With the [cold carrier](#cold-carrier),
  the role of the ingress host can read it too, and `/etc/relais/function.conf` there has
  the same values.

| Change | What you do |
|---|---|
| Another value in the same secret, such as a new key | Change the secret. While the media host is on, open a [shell](#shell-access) there and run `sudo python3 /opt/relais/boot/prepare.py`. Workers that start after that use the new value, at the latest after the next idle stop. Keep the old key valid until then. With the [cold carrier](#cold-carrier), run the command on the ingress host too. Without a shell, [create a new stack](#new-release-image-or-worker) |
| Another executable, agent name or secret | [Create a new stack](#new-release-image-or-worker) |

## Shell access

The hosts have no shell access by default: no port, no key, and the Session Manager
agent is off. With `EnableSessionManager=true` the agent runs on both hosts and their
roles get its permissions. Choose it at creation. You then use
`aws ssm start-session --target INSTANCE`. The output `MediaInstance` names the media
host, and it accepts a session only while it is on.

## Permissions

- One program requests the start of the media host. The role of the ingress host may
  start only that instance, may read both secrets of the stack and, with alerts, may
  publish to that one topic. With the [cold carrier](#cold-carrier) it may also read your
  TURN secret and your worker secret. No role may stop an instance.
- Two programs can reach the instance metadata service, which hands out the credentials
  of the role: the start program and the alerts. Every other Relais service is refused.
- Every program has its own store user. The relay and the workers run as different
  Linux users.

## Maintenance

### New release, image or worker

There is no update in place. Create a second stack, and move your name to it. Do this
regularly for a newer image, because the hosts install no security updates by themselves.

1. Lower the TTL of the A record, and wait until the old TTL has passed. Check that your
   quota has room for two more Elastic IP addresses.
2. Create the new stack with another stack name and the same `DomainName`.
3. Move the A record to the new `IngressAddress`, and give your application the new
   bearer token. New calls fail from this moment until the new host has its certificate.
4. Place a test call. Calls that run on the old stack continue, but a hang-up request now goes
   to the new stack. Wait until the calls on the old stack have ended and the TTL has passed.
5. [Delete the old stack](#delete-the-stack), without steps 1 and 2: the A record already
   points at the new one. Keep a secret or a topic of yours that the new stack uses.
   The topic that `AlertEmail` creates belongs to its stack and is deleted with it, so give
   the new stack its own `AlertEmail`.

### Hold the media host on

This needs a [shell](#shell-access). If the host is off, start it in the EC2 console
first, and stop the unit within 10 minutes:

```bash
sudo systemctl stop relais-idle-host.service    # hold
sudo systemctl start relais-idle-host.service   # end of the hold
```

Nothing starts the relay and the workers during the hold, so new calls can fail. After
30 minutes without a call you get the `media-host-unused` message.

### Replace the media host

A replacement needs a new disk for the same instance, because the ingress host starts that
one instance. It also needs a [shell](#shell-access). Without one, create a new stack.

1. Make sure that nobody calls. Start the media host in the EC2 console, and
   [hold it on](#hold-the-media-host-on), so that it does not power off during the work.
2. In the EC2 console, choose **Replace root volume** for that instance, and restore it
   to its launch state. AWS keeps the addresses and
   [reboots the instance](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/replace-root.html).
   Check that the new disk is encrypted.
3. The new disk has no record of a first boot, so the first boot should run again and
   install the same release, worker and settings. At its end `cfn-signal` reports an error,
   because the stack exists already. Ignore that error only if
   `systemctl is-active relais-idle-host.service` prints `active`. Otherwise the installation
   failed: read `/var/log/cloud-init-output.log`. Then hold the host on again, within 10
   minutes, because the new disk does not know the hold.
4. The new disk has no [list of the stopped relays](../../docs/dev/session-store.md#a-lost-relay-list),
   and calls fail until you repair it. On the **ingress** host, read the names:

   ```bash
   password=$(sudo sed -n 's/^RELAIS_REDIS_PASSWORD=//p' /etc/relais/control.conf)
   REDISCLI_AUTH=$password valkey-cli -h 10.42.0.10 -p 24720 --user control \
     hget 'relais:small:control:{control}:retirement' relay:default
   # {"<instance>":"<epoch>", ...}
   ```

   With an empty answer there is nothing to repair: only end the hold with the last command
   below. Otherwise run all of this on the **media** host. The start of the unit makes the
   directory. Repeat the `printf` command for each instance:

   ```bash
   sudo systemctl stop relais-idle-host.service
   sudo systemctl start relais-relay@b.service && sudo systemctl stop relais-relay@b.service
   printf '\n%s' '<instance>' |
     sudo -u relais sh -c 'umask 077; cat >>/var/lib/relais-relay/b.sock.lock'
   sudo systemctl start relais-idle-host.service
   ```
5. Place a test call. Then delete the old volume, if AWS kept it: it holds the settings
   and is billed.

A new disk for the ingress host loses the store, the certificate and all call state.
Create a new stack instead.

## Delete the stack

1. Stop new calls in your application, and wait until the calls have ended.
2. **Delete or move the A record first**, and wait for its TTL. After the deletion someone
   else can get the released address, then a certificate for your name, and then the
   tokens of your callers.
3. Delete the stack. This deletes both hosts with their disks, the addresses, the store and
   the two secrets.
4. Delete what you made yourself and no other stack uses: the secret for your worker, your
   TURN secret, your own topic, and volumes that an earlier replacement of the disk left.

## Limits

- **One of each.** There is one ingress host, one store and one media host, in one
  availability zone. While the ingress host is down, no call can start. If the media
  host fails, its calls end and it starts again. If one worker crashes, the other one
  on the same host takes over its calls, within the
  [guarantees of a takeover](../../docs/guarantees.md).
- **A lost ingress disk loses the store**, the certificate and all call state. There
  is no backup.
- **No update in place.** The first boot installs the release, the packages and the
  settings. Later boots use only the disk. A changed parameter does not reach a
  running host, and a change that replaces an instance can fail, because the old one
  still holds the fixed network interface.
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

## Change the template

The template embeds copies of its files. Edit the source, then refresh and check:

```bash
python3 deploy/aws-small/tests/sync-files.py --write
python3 deploy/aws-small/tests/policy.py
python3 deploy/aws-small/tests/alerts-test.py
deploy/aws-small/tests/check-release-test.sh
```

The Python tools need the packages in `deploy/aws/tests/requirements.txt`.
`TestSmallAWSTemplateStoreUsers` in `cmd/relais-signal` runs every program with its
own store user from [store.conf](boot/store.conf). `rehearsal.sh` changes the machine
that it runs on, so use it only on a disposable one.
