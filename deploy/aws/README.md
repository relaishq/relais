# AWS fixed-pool preview

[preview.yaml](preview.yaml) is a public, native CloudFormation template for
creating Relais in your own account. This change creates no AWS resources.
**This is a reviewable preview candidate. Single-control restart recovery (#193)
is tested locally for the fixed-pool topology on standalone Redis and Redis
Cluster. Paid AWS acceptance still blocks public use.** There is no launch link
or selected release.

Read [ADR 0011](../../docs/adr/0011-deploy-and-autoscale.md) and the
[deployment guide](../../docs/deploy.md). The template supports only a new,
dedicated IPv4 VPC. It has no vendor access role, existing-VPC option,
autoscaling, lifecycle hooks, MemoryDB, SSH ingress, or key pair.

## Resources and idle footprint

An Availability Zone (AZ) is a separate failure location within one region.
Both profiles use two AZs. The table shows the default release worker running
`echo`. A [custom worker deployment](#deploy-a-custom-go-worker) uses one fewer
relay instance, root volume, network interface and Elastic IP in either profile.
These resources exist with **zero calls**:

| Resource | `lean` (default) | `resilience` | Reachability |
| --- | ---: | ---: | --- |
| Worker EC2 instances / encrypted 16-GiB gp3 root volumes | 2 / 2 | 3 / 3 | Private subnets |
| Relay EC2 instances / encrypted root volumes | 2 / 2 | 2 / 2 | One per public subnet; only UDP 24780 inbound |
| Shared control-and-signaling instance / encrypted root volume | 1 / 1 | 0 | Private subnet |
| Separate control and signaling instances / encrypted root volumes | 0 | 2 / 2 | Private subnets |
| Total EC2 instances / root volumes | 5 / 5 | 7 / 7 | As above |
| Valkey nodes: one shard, primary and replica | 2 | 2 | Private; different AZs |
| Application Load Balancer (ALB) / HTTPS listener / target group | 1 / 1 / 1 | 1 / 1 / 1 | Public 443; private HTTPS targets |
| WAF web ACL / rate rule | 1 / 1 | 1 / 1 | Attached to the ALB |
| NAT gateways / their Elastic IPs | 1 / 1 | 2 / 2 | Public subnets; outbound connections |
| Retained relay Elastic IPs / primary network interfaces | 2 / 2 | 2 / 2 | One stable caller address per relay host |
| Secrets Manager generated secrets | 6 | 6 | AWS API; exact role grants |
| VPC / public subnets / private subnets / internet gateway | 1 / 2 / 2 / 1 | 1 / 2 / 2 / 1 | Dedicated network |
| Security groups | 7 | 7 | Relay, worker, control, signaling, ALB, store; one host group for the clock probe |
| Store role users / user group / subnet group / parameter group | 3 / 1 / 1 / 1 | 3 / 1 / 1 / 1 | Valkey disables default user automatically |
| Explicit subnet address reservations / metadata handle | 4 / 1 | 4 / 1 | No interfaces or running compute |
| Worker launch template / fixed-size group | 1 / 1 | 1 / 1 | Replaces lost worker instances |
| IAM instance roles / instance profiles | 5 / 5 | 5 / 5 | Only the profile's hosts use them |
| CloudWatch alarms / custom metrics | 7 / 9 | 7 / 9 | [Default alerts](#default-alerts); 6 / 8 with a custom worker, none with `EnableDefaultAlarms=false` |
| SNS topic / email subscription | 0 or 1 / 0 or 1 | 0 or 1 / 0 or 1 | Only with `AlertEmail` |
| Lambda function with its retry setting and invoke permission / schedule / log group / IAM role / alarm / metric | 0 or 1 each | 0 or 1 each | Only with `CheckCallURL`: the [scheduled test call](#scheduled-test-call). Outside the VPC, no inbound path |

The second relay adds one more always-on relay instance, one encrypted root
volume, one network interface and one more public address. Both relays stay
running with zero calls. There is no relay-count parameter.

NAT provides egress to GitHub release artifacts, AWS APIs and
future provider HTTPS APIs. The lean profile routes both private subnets through
one NAT in AZ A. Resilience uses one NAT per AZ. NAT gateways, public IPv4
addresses, ALB, WAF, EC2, EBS, Valkey, secrets and store snapshots are part of
the idle resource inventory. Data transfer, requests and logs can add usage.
No dollar estimate or measured capacity is supplied. NAT's inbound and address
behavior is documented in [AWS NAT gateways](https://docs.aws.amazon.com/vpc/latest/userguide/vpc-nat-gateway.html)
(read 2026-10-19).

## Parameters and initial creation

| Parameter | Selection |
| --- | --- |
| `Profile` | `lean` or `resilience`; default `lean` |
| `ReleaseVersion` | Required stable version with signal `/health` and authenticated registration, `0.5.0` or newer, without `v`; **no default** |
| `ArchiveSHA256` | Required lowercase SHA-256 of that release's Linux archive for the selected architecture |
| `WorkerArtifactURL` | Optional public HTTPS URL for a raw Linux worker executable. An empty value selects the release worker. |
| `WorkerArtifactSHA256` | Supply the executable's 64-digit hexadecimal SHA-256 together with its URL. Leave both empty for the release worker. |
| `WorkerAgent` | Agent registration passed to `-agent`. Start with a letter or digit. Subsequent characters can also include `.`, `_`, `-` and `/`. Defaults to `echo`. |
| `WorkerSecretArn` | Optional full ARN of your own secret with the settings of a [model-bridge worker](#run-a-model-bridge-worker). Only worker hosts can read it. Empty by default |
| `Architecture` | `arm64` (Graviton default) or `x86_64` (archive suffix `amd64`) |
| `ArmInstanceType`, `X86InstanceType` | Defaults `m7g.large` and `m7i.large`; check regional availability and architecture compatibility |
| `ImageId` | Required explicit **standard AL2023 AMI ID** matching `Architecture`; no default or changing SSM alias |
| `CertificateArn` | Your ACM certificate in the stack region; no certificate or DNS zone is created |
| `EnableSessionManager` | `false` by default; `true` grants the limited SSM agent permissions and enables its service |
| `EnableDefaultAlarms` | `true` by default. `false` creates no alarms, topic, publish permission or alert probe. Choose at creation: see [turn alerts on or off](#turn-alerts-on-or-off) |
| `AlertEmail` | Optional. Creates an SNS topic that sends every alert to this address. Masked in stack descriptions; [every update must pass it again](#connect-or-change-a-destination) |
| `AlertTopicArn` | Optional ARN of your own standard SNS topic in the stack's region. The template refuses it together with `AlertEmail` |
| `FailureReport` | `release` by default: what the chosen release does by itself. From v0.7.0, that sends [failure reports](#failure-reporting) to the Relais project. `log` keeps them on the control host, `off` makes none. Choose at creation |
| `CheckCallURL` | Empty by default, which means off. Your public calls URL, such as `https://calls.example.org/calls`, turns on the [scheduled test call](#scheduled-test-call). Set it by a stack update after your DNS name works |
| `WorkerCallCap` | Default 2, accepted range 1–8; a refusal boundary, **not** measured EC2 capacity |
| `SignalRateLimit` | Default 100 requests per source IP per five-minute window; minimum 10 |

Select a region with Valkey 9.0, `cache.m7g.large`, synchronous durability, the
EC2 types and at least two ordinary AZs. The template selects the first two
AZs. Run the [preflight](#preflight-before-creation), then review the complete
change set. Use a lowercase stack name of
at most 24 characters because it prefixes named IAM roles and store user IDs.
The stack needs `CAPABILITY_NAMED_IAM`. The template is larger than the inline
API body limit; upload the reviewed local file in the console or use your own
private S3 staging location. Release hosting is a later slice. AWS documents
[AL2023 images](https://docs.aws.amazon.com/linux/al2023/ug/ec2.html),
[CloudFormation template limits](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/cloudformation-limits.html),
and [ACM certificates for ALB](https://docs.aws.amazon.com/elasticloadbalancing/latest/application/https-listener-certificates.html)
(read 2026-10-19).

Obtain the archive digest independently from the chosen release's reviewed
checksum manifest. Boot downloads
`https://github.com/relaishq/relais/releases/download/vVERSION/relais_VERSION_linux_ARCH.tar.gz`,
checks its exact SHA-256, rejects unsafe archive members and starts nothing on
a mismatch. This template requires release **v0.5.0** or newer, which includes
authenticated worker registration and the signal health endpoint. Older releases need the template from their own tag.
No release is selected by this template.

Cloud-init uses the standard AL2023 AMI's AWS CLI v2, system Python and
`aws-cfn-bootstrap`. It downloads no OS packages, Python SDK or PyPI dependency.
Select a standard AMI containing these tools, `curl`, `shadow-utils` and `sysctl`;
minimal/custom images are unsupported. The package inventory is documented by
[AWS AL2023 standard AMI packages](https://docs.aws.amazon.com/linux/al2023/ug/amzn2-al2023-ami.html)
(read 2026-10-20). A fixed AMI ID avoids SSM alias re-resolution replacing all
hosts on an unrelated update. Review the selected AMI and package inventory in
a paid acceptance run. Changing `ImageId` is a host replacement; fixed IPs make
create-before-delete replacement unsafe. Use a separately reviewed, drained new
stack and explicit recovery/migration plan; this preview has no safe live AMI
update procedure.

Boot reads common public metadata once from `BootFiles`, a zero-compute
CloudFormation metadata handle, plus only `node.json` and `node.env` from its own
resource. Boot files and units have one shared copy (each host repeats only the small
UserData entry point); only assigned units and
binaries are installed. `relais-load` is never installed on a production host.
`tests/sync-files.py` checks both embedded content and each UserData loader.
After editing a boot file or unit, run `python tests/sync-files.py --write`
from this directory. The loader explicitly makes executable directories 0755
and `/etc/relais` 0700. Before services start, it applies a sysctl.d file raising
both UDP buffer maxima to 16 MiB. See
[DescribeStackResource](https://docs.aws.amazon.com/AWSCloudFormation/latest/APIReference/API_DescribeStackResource.html)
(read 2026-10-20).

Each fixed host and the worker group have a 15-minute `CreationPolicy`. UserData sends `cfn-signal` success
only after digest verification, secret preparation, active units and local
readiness checks. The worker group requires a success signal from every member. A failure signals
failure, and a missing signal times out, causing creation rollback. Each role's
`cloudformation:SignalResource` grant covers only its own stack ARN. The
local test checks both success and failure signals. A signal does not establish
ALB health, outside reachability or AWS durability. Verify ALB target status and
an outside test call. Paid acceptance also requires `EffectiveDurability=sync`
and the [store eviction policy check](#store-acls-and-durability). Do not expose a
public preview until #193 and those gates pass. See
[CreationPolicy](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-attribute-creationpolicy.html)
and [cfn-signal](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/cfn-signal.html)
(read 2026-10-20).

After a separately approved creation, configure your certificate's DNS name to
the `SignalLoadBalancer` output. Caller media uses `RelayIPv4:24780` or `RelayTwoIPv4:24780`, as selected by
control. Only a relay-set deployment has a `RelayTwoIPv4` output.
Each relay binds its private address and advertises its own stable
public address. In a relay set, control lists both private relay API URLs. It enrolls every
worker into both private relay paths before those pairs can carry calls. Outputs
contain no token, password, snapshot key or credential-bearing URL.

## Preflight before creation

Run [preflight.py](preflight.py) before you create the stack, including when you
create it in the console. The template itself does not run these checks. A wrong
digest, a missing quota or an unsupported region otherwise fails only after the
VPC, NAT, store and hosts exist, and the stack rolls back.

The preflight needs Python 3 and AWS CLI v2, as in AWS CloudShell. It reads one
region and your two local files, and makes no AWS changes. It runs your own `aws`
CLI with its whole configuration: credentials (for example `AWS_PROFILE`), and
any [endpoint override](https://docs.aws.amazon.com/cli/latest/userguide/cli-configure-endpoints.html)
in your config file or environment, which then receives these read calls. The
CLI may cache role credentials under `~/.aws/cli/cache`. Write the stack's
parameters as a CloudFormation parameter list, the same file `create-stack
--parameters file://params.json` takes. Use the `checksums.txt` you downloaded
and reviewed from the same release:

```sh
cat > params.json <<'JSON'
[{"ParameterKey": "ReleaseVersion", "ParameterValue": "0.10.0"},
 {"ParameterKey": "ArchiveSHA256", "ParameterValue": "<64 hex digits>"},
 {"ParameterKey": "ImageId", "ParameterValue": "ami-..."},
 {"ParameterKey": "CertificateArn", "ParameterValue": "arn:aws:acm:..."}]
JSON
python3 deploy/aws/preflight.py --region "$AWS_REGION" --stack-name "$STACK_NAME" \
  --parameters params.json --checksums checksums.txt
```

Each check prints one line, `PASS`, `WARN` or `FAIL`, and each `WARN` or `FAIL`
names its fix. The exit status is 1 when any check fails and 0 otherwise,
including with warnings. A fact the preflight cannot read, such as a denied
call, is a `FAIL` that names the missing permission. A malformed AWS response is a
`FAIL` that says `unexpected AWS response`; it does not stop the other checks.
Neither is ever a `PASS`. Parameter values reach the CLI only after they match an
AMI ID, instance type or certificate ARN pattern, and only as one `--option=value`
argument each.

| Check | What it reads | Result |
| --- | --- | --- |
| `stack.name` | The name | 1–24 lowercase letters, digits and single hyphens, starting with a letter |
| `alerts.destination` | `EnableDefaultAlarms`, `AlertEmail`, `AlertTopicArn` | `WARN` when alarms are on and would notify nobody |
| `alerts.test-call` | `CheckCallURL`, `EnableDefaultAlarms`, `ReleaseVersion` | The [scheduled test call](#scheduled-test-call) is off, or its alarms are on and the release is newer than 0.6.0 |
| `region.tested` | The region | `WARN` outside the tested regions (now only `us-east-1`); the checks below still decide |
| `region.zones` | Zones and default subnets | At least two zones for `Fn::GetAZs` to select |
| `region.instance-type` | The selected instance type and its zone offerings | Matches `Architecture`, supports automatic recovery and is offered in the expected zones |
| `region.valkey` | ElastiCache engine versions | Valkey 9.0 (`valkey9` family) is offered |
| `region.certificate` | The certificate | In this region and `ISSUED` |
| `version.release` | `ReleaseVersion` | 0.5.0 or newer, the template floor |
| `version.archive` | `checksums.txt` | `ArchiveSHA256` equals the entry for this version and architecture |
| `version.image` | The AMI | Available, Amazon-owned standard AL2023 for `Architecture`, not minimal |
| `quota.vcpu` | Pending and running On-Demand instances, including hidden managed instances; your Capacity Reservations | Standard-family vCPUs in use plus the stack's need fit the quota |
| `quota.elastic-ip` | Elastic IPs, except addresses from your own (BYOIP) pools | In use plus the stack's need fit the quota |
| `quota.vpc`, `quota.internet-gateway` | VPCs and internet gateways your account owns (`sts get-caller-identity`) | In use plus the stack's need fit each quota |
| `quota.alb` | Application Load Balancers | In use plus the stack's need fit the quota |
| `quota.nat-gateway` | NAT gateways per zone | One more fits in each zone that gets a NAT |

The stack needs 5 instances and 3 Elastic IPs (`lean`) or 7 and 4
(`resilience`); a custom worker needs one fewer of each. Both profiles need one
VPC, internet gateway and Application Load Balancer, and one NAT gateway per
zone in use (one for `lean`, two for `resilience`). Retained Elastic IPs and
VPCs from deleted stacks count against these quotas.

A Capacity Reservation that you own counts with its full reserved size while it
is `assessing`, `scheduled`, `pending`, `active` or `delayed`, even when it is
unused or another account uses it. A scheduled reservation counts its committed
size. An instance running in a reservation is not counted twice, but a reservation
never counts fewer instances than are running in it. An instance in a reservation another account owns still counts, which
can overstate your usage. The vCPU check asks for managed instances with
`--include-managed-resources`. If your CLI does not know that option, the check
warns `could not verify managed instances` and never passes; upgrade the CLI and
run it again. The CLI reference documents the option but no minimum version;
aws-cli 2.27.49 does not have it. See
[Capacity Reservation quotas](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-capacity-reservations.html),
[shared reservations](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/capacity-reservation-sharing.html),
[managed instances](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/amazon-ec2-managed-instances.html),
[describe-instances](https://docs.aws.amazon.com/cli/latest/reference/ec2/describe-instances.html) and
[Elastic IP addresses](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/elastic-ip-addresses-eip.html).

AWS does not guarantee the order in which `Fn::GetAZs` lists zones. The
preflight expects the first two in name order among the zones that have a
default subnet, or among all zones when none does. A shortfall in an expected
zone fails. A shortfall in another zone that `Fn::GetAZs` could still return
warns `could not verify`. When Service Quotas returns no applied value, the
preflight compares against the AWS default and warns that it could not verify
the applied value. See
[Fn::GetAZs](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/intrinsic-function-reference-getavailabilityzones.html),
[GetServiceQuota](https://docs.aws.amazon.com/servicequotas/2019-06-24/apireference/API_GetServiceQuota.html),
[On-Demand quotas](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-on-demand-instances.html),
[EC2 quotas](https://docs.aws.amazon.com/general/latest/gr/ec2-service.html),
[VPC quotas](https://docs.aws.amazon.com/general/latest/gr/vpc-service.html) and
[load balancer quotas](https://docs.aws.amazon.com/general/latest/gr/elb.html)
(read 2026-12-18).

Grant the identity that runs it only these read-only actions:
`sts:GetCallerIdentity`, `ec2:DescribeAvailabilityZones`, `ec2:DescribeSubnets`,
`ec2:DescribeInstanceTypes`, `ec2:DescribeInstanceTypeOfferings`,
`ec2:DescribeImages`, `ec2:DescribeInstances`,
`ec2:DescribeCapacityReservations`, `ec2:DescribeAddresses`,
`ec2:DescribeVpcs`, `ec2:DescribeInternetGateways`,
`ec2:DescribeNatGateways`, `elasticloadbalancing:DescribeLoadBalancers`,
`elasticache:DescribeCacheEngineVersions`, `acm:DescribeCertificate`,
`servicequotas:GetServiceQuota` and `servicequotas:GetAWSDefaultServiceQuota`.

It does not check `cache.m7g.large` or synchronous durability in the region,
which have no read API; the tested regions cover them. It does not check
non-Standard instance families, other quotas, IAM role or store user names
left by a deleted stack of the same name, or a custom worker URL.
[tests/preflight-test.py](tests/preflight-test.py) covers a pass for each
profile, worker and architecture, and each failure, with a fake AWS CLI.

## Deploy a custom Go worker

Build a Go executable that registers your agent with `pkg/workerapp` and
`pkg/agent/v2`. Use the same Relais SDK tag as the stack's `ReleaseVersion`.
The [agent guide](../../docs/build-an-agent.md#register-the-factory-and-tasks)
shows the factory and task registration. To build the keyless example from
that release's source checkout for the default arm64 stack, run

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -tags noasm -o relais-worker ./examples/delayed-loopback
shasum -a 256 relais-worker
```

For `Architecture=x86_64`, set `GOARCH=amd64`. For your own module, build
your worker's main package in place of `./examples/delayed-loopback`.
Publish the executable bytes at a stable HTTPS URL on any host the worker can
reach on TCP 443. The URL is stack metadata. Use a URL that allows anonymous
downloads and contains no credentials. Replacement workers need the same bytes.

In the CloudFormation **Parameters** step for a new stack, supply the usual
release and network settings and set these three parameters:

| Parameter | Example value |
| --- | --- |
| `WorkerArtifactURL` | `https://artifacts.example.org/delayed-loopback/v1/linux-arm64/relais-worker` |
| `WorkerArtifactSHA256` | The 64 hex digits printed by `shasum` |
| `WorkerAgent` | `delayed-loopback/v1`, the exact registered name |

Worker hosts fetch the executable and verify its digest before installing or
starting it. A mismatch writes `artifact digest mismatch; installation refused`
to the host's cloud-init output log and sends a failed creation signal for
`WorkerPool`. Other hosts use the release archive and its separate `ArchiveSHA256`.
Custom artifacts skip the release archive compatibility check. Build against the
SDK tag matching `ReleaseVersion`. A protocol mismatch can surface as a worker
smoke timeout. Switching between release and custom workers, or changing the
agent, requires a new stack. Stack updates do not support either switch.
The raw executable has its own digest. It needs its own reviewed compatibility
manifest for the [upgrade or rollback gate](#compatibility-gate-before-upgrade-or-rollback).

Setting a worker URL or selecting an agent other than `echo` automatically
selects one relay host. Both `lean` and `resilience` keep their normal worker
counts. Control uses that relay's private API and callers use `RelayIPv4`.
The standby process shares the relay host. **Loss of that host ends its calls.**

Before each worker signals successful boot, it asks private control to place an
Opus call on that worker by name. It requires an SDP answer accepting audio,
checks the answering session's agent identity on the worker, then ends the
call. This smoke check gates stack creation. After creation, a replacement
worker that fails the smoke check keeps running its digest-pinned executable.
This tests signaling and agent creation. Use an outside caller to verify
ALB reachability, ICE/DTLS, and the application's media response. For the
example, speak for two seconds and listen for delayed playback.
The [offline smoke test](../../pkg/controlplane/aws_worker_smoke_test.go) also
checks that the example returns the caller's Opus payloads after its recording
and playback delay, and that an echo worker fails the custom-agent check.

### Run a model-bridge worker

A [model bridge](../../docs/adr/0021-realtime-model-bridge.md) connects a call
to a hosted realtime model. Start from
[`examples/model-bridge`](../../examples/model-bridge/main.go) in the source of
the stack's release, and publish the executable as above. Use a release newer
than `0.5.0`: the source of `0.5.0` has no model bridge.

1. Create a secret in AWS Secrets Manager, in the stack's account and region.
   Its value is one JSON object. The console's key/value editor writes this form.

   ```json
   {
     "RELAIS_MODEL_API_KEY": "YOUR_VENDOR_KEY",
     "RELAIS_MODEL_ENDPOINT": "https://api.openai.com",
     "RELAIS_MODEL_ICE_TCP": "1"
   }
   ```

   Use the default encryption key `aws/secretsmanager`. The template grants no
   `kms:Decrypt`, so a worker host cannot read a secret under your own KMS key.
2. Create the stack with `WorkerArtifactURL`, `WorkerArtifactSHA256`,
   `WorkerAgent=model` and `WorkerSecretArn`, the full ARN of the secret.

| Name in the secret | Value |
| --- | --- |
| `RELAIS_MODEL_API_KEY` | Required. The vendor's key |
| `RELAIS_MODEL_ENDPOINT` | Required. The vendor's HTTPS origin |
| `RELAIS_MODEL_ICE_TCP` | `1` sends the media of `openai-gpt-live/v1` over TCP. **Needed on this stack**, unless you use a TURN server |
| `RELAIS_MODEL_TURN_URL`, `RELAIS_MODEL_TURN_USERNAME`, `RELAIS_MODEL_TURN_CREDENTIAL` | Your own TURN server over TLS on port 443, in place of `RELAIS_MODEL_ICE_TCP` |
| `RELAIS_MODEL_ADAPTER` | `openai-gpt-live/v1` (default) or `raw-opus-ws/v1`, which needs neither network setting |

**Worker hosts can open only TCP 443 to the internet.** Without
`RELAIS_MODEL_ICE_TCP` or a TURN server, a GPT-Live session cannot connect, but
the vendor can bill each attempt.

- **Other names are refused.** So is a value that is empty, or has a space, a
  quote, a backslash or a character outside ASCII, a name that appears twice, and
  a secret without the key or the endpoint. The host then starts no
  worker, and stack creation fails. The cloud-init output log says
  `worker secret refused`, and never shows the secret. This check stops a wrong
  name and keeps the secret from replacing a Relais setting or credential.
- **Access.** Of the stack's roles, only the worker role can read the secret. Boot writes the values to
  `/run/relais/worker.env` (root, mode 0600). They are in the worker's initial
  process environment, which root and the worker's own user can read. The
  support bundle removes the key and the TURN username and credential, except a
  value shorter than eight characters: use longer ones.
- **A wrong value** that boot cannot judge, such as `true` for
  `RELAIS_MODEL_ICE_TCP`, stops the worker with exit code 78. systemd does not
  retry it, and the journal names the setting without its value.
- **Split checkpoints.** A model bridge needs `-agent-split-checkpoints`. The
  launcher adds the flag when the secret holds `RELAIS_MODEL_API_KEY`.
- **The boot smoke call** opens no model session, so a wrong key does not stop
  the boot. Place a test call to check the key.
- **Rotation.** `relais-prepare.service` reads the secret when a host boots, and
  writes `/run/relais/worker.env`. **A restart of the worker service reuses that
  file, so it does not read the new key.** Only a host boot or a restart of
  `relais-prepare.service` does. Keep the old key valid until every worker host
  has read the new one. If the secret is missing or refused then, that host starts
  no worker.
- **Template without this parameter.** An update to such a template removes the
  worker role's access. A host that already runs keeps the key in its prepared
  file, also when the worker service restarts. After its next boot, and on every
  new host, no model-bridge worker starts.

`TestAWSTemplateStartsModelBridge` runs the real boot scripts and the example
against a fake model on loopback. The live TCP 443 check ran on a developer
machine. A model bridge on a real AWS worker is **NOT-RUN**.

## Operator relay prerequisite

When `EnableSessionManager=true`, boot installs `nftables` on `RelayHost` and
`RelayTwoHost` for the relay-isolation fault. After verifying the release archive,
`install.sh` runs `dnf install -y nftables` with a 120-second timeout and a
10-second forced-stop grace period, then checks `nft --version`. Either failure
stops boot before any component starts; user-data sends a failed `cfn-signal`.
The condition uses the node's `relay` component and `ssm` setting. Other hosts,
and relays with SSM disabled, install no new packages.

Both relay interfaces use `RelayGroup`. Its existing `RelayInternetEgress` rule
allows TCP 443 to `0.0.0.0/0`, explicitly including OS packages. The relays use
public subnets with an internet route and their own public addresses. No security
group change is needed for HTTPS package repositories. Repository availability
still needs the deployed boot check.

## Time sync for clock admission

Clock admission needs at least 10 distinct chrony updates from each host in its
120-second window. The image default polls every 16 s, which gives about 7.
Before any component starts, `install.sh` replaces `/etc/chrony.conf` on every
host with the same file, then runs `systemctl enable chronyd.service` and
`systemctl restart chronyd.service`:

| Setting | Value | Effect |
| --- | --- | --- |
| Source | `server 169.254.169.123 prefer iburst minpoll 3 maxpoll 3` | The image's link-local platform time source, polled every 8 s: about 15 updates per 120 s. Security groups do not filter link-local traffic |
| Other sources | None | No pool, `/etc/chrony.d` drop-in or hardware clock reference is loaded |
| Tracking log | `logdir /var/log/chrony`, `log tracking` | One row per clock update in `/var/log/chrony/tracking.log` |
| Clock error | `maxclockerror 1` | 1 ppm, chrony's default, stated explicitly |
| Leap seconds | `leapsecmode system`, no `leapsectz` | chrony's default; the platform source smears leap seconds, so every host follows the same smear |
| Start-up | `driftfile /var/lib/chrony/drift`, `makestep 1.0 3`, `rtcsync` | Standard chrony start-up settings |

Each tracking row has 14 columns. [Operator gates](../../docs/dev/operator-gates.md)
describes the reader's columns, cursor and break rules, and the
[selection window](../../docs/dev/operator-gates.md#clock-selection-and-binding).
The reader takes only new complete rows from `/var/log/chrony/tracking.log`
and never parses chrony configuration. To check a host by hand, run
`sudo tail -n 20 /var/log/chrony/tracking.log`. Expect a new row about every
8 s (15 per 120 s), column 3 `169.254.169.123`, column 8 `N` (normal leap
status) and column 14 the maximum error in seconds. `chronyc -n sources` should
show one source with Poll `3`. The 15-per-120-s rate is calculated from the
poll interval, not measured; the paid acceptance run must confirm it.

## Boundaries and secrets

The only public ingress is relay **UDP 24780** and ALB **TCP 443**. HTTPS on
the ALB reaches signaling over private HTTPS 24743. The target's certificate is
self-signed; ALB does not verify backend certificates. In both profiles, the target
group probes unauthenticated `GET /health` directly on signal and accepts only
HTTP 200. The public listener forwards only `/calls`, `/calls/*`, `/status` and
`/clock`. The signaling handler further limits methods and exact paths. WAF uses
the direct source IP, disables sampled requests and blocks excess requests.
Rate enforcement is approximate; clients behind one NAT share a budget.
[ALB target TLS](https://docs.aws.amazon.com/elasticloadbalancing/latest/application/load-balancer-target-groups.html)
and [WAF rate rules](https://docs.aws.amazon.com/waf/latest/developerguide/waf-rule-statement-type-rate-based.html)
describe these limits (read 2026-10-19).

### Signaling health

`GET /health` returns one JSON field, for example `{"state":"serving"}`.
At boot, a valid state with its matching 200 or 503 response confirms that signal
is listening, even while control is starting. For each probe, signal sends one
read-only request to control with a one-second deadline. When control cannot
serve and signal has an activation socket, signal then asks activation, also with
a one-second deadline. Activation reads three fields of the wake record from the
primary store. A probe never reserves a wake, starts a unit or places a call.

| State | HTTP | Meaning and load-balancer decision |
| --- | --- | --- |
| `serving` | 200 | Control is ready for admission and has an eligible worker and relay path. The target stays healthy. |
| `relay_redundancy_missing` | 200 | In a configured multi-slot pool, at least one placeable worker has only one usable relay slot. Alert on the state and keep routing to the surviving capacity. |
| `control_unavailable` | 503 | Control has no ready admission path, or signal could not obtain a valid health response by the deadline. The target fails the probe. |
| `intentionally_idle` | 200 | Control cannot serve, and the primary store shows a committed idle stop with no newer wake reservation. The target stays healthy so the next authenticated call can wake it. |
| `cannot_activate` | 503 | Control cannot serve, and the service manager refused the latest answered start for the current generation. Read the `relais-control activate` journal for the refusal. The target fails the probe. |

A usable relay slot has a current worker/relay pairing and accepts placement.
Single-relay setups report admission readiness. This probe does not observe
same-host standby processes, free call capacity or end-to-end media.

Without one of these two proofs, a missing control reports `control_unavailable`:

- A deployment that has never woken has no committed stop.
- Zero calls, an idle proposal and individual retirement receipts are not a
  committed stop.
- A start request that timed out, or `systemctl` exit status 1, has an unknown
  result. A masked unit exits with 1. Exit statuses 3 to 6 are refusals.
- Activation queues starts and does not wait for them. A unit that starts and then
  exits is not a refused start.

`TestPublicHealthProcesses` checks serving, a drained relay and killed control
through HTTPS. `TestColdFirstCallThroughPublicSignal` checks that a probe with
stopped control leaves the wake record absent and the launch count at zero.
`TestPublicCallAfterIdleCommit` checks `intentionally_idle` after a real committed
stop, and `TestColdCreateWhileUnitStartFails` checks `cannot_activate`.

| Source group | Destination group | Allowed private path |
| --- | --- | --- |
| Worker | Relay | UDP 24781, worker leg |
| Relay | Worker | UDP 24711, private media |
| Control | Worker | TCP 24701, worker API |
| Worker | Control | TCP 24710, heartbeats and coordination |
| Control | Relay | TCP 24700, relay API |
| Signaling | Control | TCP 24710, bounded frontend |
| ALB | Signaling | TCP 24743, HTTPS and health checks |
| Relay, worker, control | Store | TCP 6379, TLS and Cluster discovery |
| Host | Host | TCP 24891, host clock probe |

Each path has matching ingress and egress rules. Every EC2 host, and no
other resource, is a member of the host group; the clock probe rule's source is
that group, so the port is closed to the internet, the ALB and the store. There is no VPC-wide private
API ingress. HTTPS egress is the only internet egress rule. An unusable loopback
ICMP rule suppresses each group's implicit allow-all egress. The VPC DNS
resolver is handled by AWS and is not filtered by security groups. Security
groups are stateful, so responses do not need reverse ingress rules. See
[AWS security-group rules](https://docs.aws.amazon.com/vpc/latest/userguide/security-group-rules.html)
(read 2026-10-19).

Component ports use 24700–24781 and the clock probe uses 24891, below Linux’s default ephemeral range
32768–60999. The policy check rejects any unreserved component port within
that range. This avoids outgoing boot connections taking a service port before
its listener binds. No ephemeral-port reservation is needed; UDP buffer limits
are configured separately as described above.

Every instance requires IMDSv2 with a one-hop response limit and encrypted EBS.
Application services deny access to the IPv4 metadata address through systemd,
run as separate unprivileged users, have no Linux capabilities and use a read-only
system filesystem. Each host's active relay and standby deliberately share one user, host PID
namespace and binary inode so ADR 0004 fencing can work; they do not hide `/proc`
from each other. Review the actual Linux and AMI behavior in a paid run.
[AWS metadata settings](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-properties-ec2-instance-metadataoptions.html)
and [encrypted EBS mappings](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-properties-ec2-instance-ebs.html)
were read 2026-10-19.

Secrets Manager generates six independent secrets. These are a 32-byte hex snapshot key,
a signaling token, a worker registration credential and three role-specific store passwords. CloudFormation
passes password dynamic references only to ElastiCache user resources. At boot,
root fetches exact permitted ARNs and writes root-owned 0600 files under
`/run/relais` (directory 0700). The public `/opt/relais`, `boot/` and `bin/`
directories have mode 0755 so service users can traverse them. Credential
directories and files keep their restricted modes. systemd reads each
component's `EnvironmentFile`;
signaling uses `LoadCredential` and `-token-file`. Values never enter UserData,
outputs, process arguments or boot logs. Secret-fetch errors are replaced with a fixed
failure message. The fake-source switches exist only for the local test; the
stack never sets them. Secrets refresh at host boot; rotation is not automatic.
[AWS generated secrets](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-properties-secretsmanager-secret-generatesecretstring.html)
and [dynamic reference limits](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/dynamic-references-secretsmanager.html)
were read 2026-10-19.

| Instance identity | Exact secret reads |
| --- | --- |
| Relay | Relay store password |
| Worker | Worker store password, snapshot key, worker credential, and your own secret when `WorkerSecretArn` is set |
| Control | Control store password, snapshot key and worker credential |
| Signaling | Signaling token |
| Shared lean host | Control password, snapshot key, worker credential and signaling token |
| Scheduled test call function, only with `CheckCallURL` | Signaling token |

All host identities may describe resources for boot metadata and signal outcomes only
within their own stack. The stack ARN ends with `/*` because CloudFormation allocates the stack
ID. This grant exposes public configuration and secret ARNs throughout that
stack, not secret values. No runtime role has `iam:PassRole`, EC2 mutation,
secret enumeration, secret writes or wildcard actions. Two kinds of statement use
`Resource: '*'`: the optional SSM channel actions, which have no resource-ARN
scope, and `cloudwatch:PutMetricData`. That one action is granted only to the
control host's role (`STACK-shared` in lean, `STACK-control` in resilience) and to
the scheduled test call's role (`STACK-check`), only
with `EnableDefaultAlarms=true`, and only for the `Relais` namespace. The
namespace condition is AWS's documented way to
[limit PutMetricData](https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/iam-cw-condition-keys-namespace.html)
(read 2026-12-23). It does not separate two Relais stacks in one account and region.
The optional `ssm:UpdateInstanceInformation` grant uses the account/region EC2
instance ARN prefix and requires both this stack's `RelaisStack` tag and the
role's `RelaisRole` tag. Its instance-ID suffix is a documented wildcard because
the instance role must exist before its instance ID is allocated. The parameter removes these
grants and masks the agent by default. Modern SSM uses `ssmmessages`; old
`ec2messages` fallback is not granted. See
[SSM message APIs](https://docs.aws.amazon.com/systems-manager/latest/userguide/systems-manager-setting-up-messageAPIs.html)
and [Systems Manager authorization](https://docs.aws.amazon.com/service-authorization/latest/reference/list_ssm.html)
and [message channel authorization](https://docs.aws.amazon.com/service-authorization/latest/reference/list_ssmmessages.html)
(read 2026-10-19).

Use a separate, customer-controlled CloudFormation execution role. Its
`iam:PassRole` permission for EC2 must list only these five exact role ARNs:
`STACK-relay`, `STACK-worker`, `STACK-control`, `STACK-signal`, `STACK-shared`.
Require `iam:PassedToService: ec2.amazonaws.com`. For `CheckCallURL` it also needs
`iam:PassRole` for `STACK-check` with `iam:PassedToService: lambda.amazonaws.com`, and
permission to manage this stack's Lambda function, EventBridge rule and log group. The principal passing the
CloudFormation execution role must separately name only that execution role and
require `cloudformation.amazonaws.com`. Never grant account-wide PassRole.
The template does not create or broaden your deployment principal. See
[AWS PassRole guidance](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_roles_use_passrole.html)
(read 2026-10-19).

A compromised root process on the shared lean host has that host's combined
IAM scope. Separate service users and metadata denial reduce accidental access;
they do not turn a shared host into separate trust domains. Internal HTTP still
has no peer authentication and can carry key material. This dedicated private
network is the preview trust boundary. No peering or unrelated workloads belong
inside it. Mutual authentication is a later general-release gate.

## Store ACLs and durability

The store explicitly selects Valkey 9.0, Cluster mode **enabled**, one shard,
a primary in AZ A, a replica in AZ B, automatic failover, Multi-AZ,
`Durability: sync`, TLS required and encryption at rest. cfn-lint **1.57.2**
bundles and accepts the durability property; checks fail if it is absent.
Never substitute `async` or `default`. See
[CloudFormation replication groups](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-elasticache-replicationgroup.html)
and [durability prerequisites](https://docs.aws.amazon.com/AmazonElastiCache/latest/dg/Durability.Limitations.html)
(read 2026-10-19).

The store binds a Valkey 9 parameter group with `cluster-enabled=yes` and
`maxmemory-policy=noeviction`. At the memory limit, a write that needs more
memory can fail. Valkey must preserve ownership leases and resumable state.

After deployment, verify the policy alongside effective durability. The
component ACLs exclude `CONFIG` and `INFO`, so control reports `store_requirements`
level `unverified` here; that is expected. Use the ElastiCache API to read the stack's
replication group and its member clusters. Require each member's
`CacheParameterGroup.ParameterApplyStatus` to be `in-sync` with no nodes
pending reboot. For each attached group, read `DescribeCacheParameters` and
require `maxmemory-policy` to equal `noeviction`. A missing value, a pending
change or an eviction-enabled policy fails acceptance.

After stack creation or update, run the template readiness checker from the
repository root. The operator needs `cloudformation:DescribeStackResource`,
`elasticache:DescribeReplicationGroups`, `elasticache:DescribeCacheClusters`,
and `elasticache:DescribeCacheParameters`. The checker exits nonzero if it
cannot verify either member's effective policy.

```sh
python3 deploy/aws/boot/ready.py --store-policy "$STACK_NAME" "$AWS_REGION"
```

| Store identity | ACL boundary |
| --- | --- |
| `relay` | Selectors separate Lua key declaration, ownership/route reads, relay-tenure/route writes and lifecycle cleanup deletes. The route fence uses `HMGET` on `relais:preview:control:{control}`. This grants reads of named fields in that hash. Cannot directly write a worker lease, read snapshot/frame ciphertext, allocate epochs or load scripts. No snapshot encryption key. |
| `worker` | Explicit session, encrypted snapshot/frame, index, route and fencing commands under `relais:preview:*`, including component `TYPE`/`HEXISTS` and cold-node `SCRIPT LOAD`. No administrative command category. |
| `control` | Its own password and the same explicit namespace commands. Current control opens the full store; do not claim a read-only identity. |

Exactly three password users are attached. There is no custom `default` user:
Valkey groups accept password/IAM users and automatically disable the default
user when attached. The policy pins each access string to its exact token list,
the attached user group and its three users. The local Cluster applies these
strings unchanged (selectors are single ACL arguments).

Relay lifecycle reads declare lease/state/record/epoch/routes/ended keys and the
component families `setup`, `checkpoint`, `work` and `history`. The read/prune
script may delete expired session data. The Lua selector permits those declared
keys; separate command selectors allow ownership/route reads, route and relay
lease hash writes, and the required cleanup `DEL`. Permission to declare a Lua
key does not grant arbitrary inner commands on it. A relay cannot `HSET` or `DEL` a
worker lease (including from arbitrary Lua), `GET` a snapshot, read frame keys, run `CONFIG` or `SCRIPT LOAD`.
Cleanup can delete snapshot ciphertext; this is an explicit remaining privilege.
The local test checks denials on all Cluster nodes and kills the primary during
a live call to require route restoration and continuing audio. Narrowing these
writes uses selectors and requires no binary change. See
[AWS RBAC and selectors](https://docs.aws.amazon.com/AmazonElastiCache/latest/dg/Clusters.RBAC.html)
(read 2026-10-20).

## Default alerts

**Without a destination, nobody is notified.** The alarms are on by default, but
they send messages only when you set `AlertEmail` or `AlertTopicArn`. With
neither, a failure changes only an alarm's state in the CloudWatch console. The
[preflight](#preflight-before-creation) warns about this.

The alarms cover failures that Relais does not repair by itself. To receive them:

1. Create the stack with `AlertEmail=you@example.org`.
2. Open the confirmation link that AWS sends to that address. **Until you do, no
   alert reaches you.**
3. [Check the current alarm states](#connect-or-change-a-destination) once.

To use a topic that you already have, set `AlertTopicArn` instead. The topic's
policy must let CloudWatch in this account publish to it. An encrypted topic needs a
customer managed key that also allows CloudWatch
([SNS key policy](https://docs.aws.amazon.com/sns/latest/dg/sns-key-management.html),
read 2026-12-23).

You receive one message when an alarm fires and one when it clears. A new stack also
sends up to seven healthy (`OK`) messages, one as each alarm gets its first data. The
one for call setups comes about 15 minutes after control starts. They need no action.

Once a minute, a probe on the control host reads control's private health and
metrics and publishes numbers to the CloudWatch namespace `Relais`, with the stack
name as the only dimension. `CallSetupFailures15m` and `CallSetupSuccesses15m` are the
counts of the last 15 to 17 minutes, not of the last minute: do not add them up.
`CapacityRefusalMinutes` is the time from the first capacity refusal to the latest one.
An alert holds the alarm's text, state, threshold and numbers, plus the account, region
and resource names that AWS adds. It holds no media, transcripts, IP addresses, keys or
call IDs.

| Alarm | Meaning | Fires when | Time until it fires | What to do |
| --- | --- | --- | --- | --- |
| `ControlUnavailableAlarm` | New calls are refused | `ControlServing` is 0 in the last 6 samples | about 6–8 min | If the worker or store alarm also fired, start there. Otherwise read the `relais-control` journal on the control host, then restart that service |
| `NoReadyWorkerAlarm` | No worker is ready. This is worker readiness, not free capacity | `PlaceableWorkers` is 0 in the last 6 samples | about 6–8 min | Look at the worker Auto Scaling group's activity and instance health. If instances keep being replaced, check the worker artifact and `relais-worker` journal. A worker that an operator drained stays out of service after a restart: see [how a draining mark ends](../../docs/deploy.md#how-a-draining-mark-ends) for the `/replace` step |
| `StoreRequirementAlarm` | The session store does not acknowledge control's lease | `StoreLeaseHealthy` is 0 in the last 6 samples | about 6–8 min | Look at the Valkey replication group's status and events. Do not delete or recreate it: it holds the state of live calls |
| `RelayRedundancyMissingAlarm` | Calls work, but at least one ready worker has only one usable relay, so its calls cannot survive losing that relay. Other workers may still have both | `RelayRedundancy` is 0 in the last 15 samples | 15–17 min | Look at both relay hosts in EC2 and their `relais-relay` journals, then at the worker journals. If you drained a relay on purpose, end the drain. With a custom worker this alarm does not exist, because there is one relay |
| `CallSetupFailuresAlarm` | Callers reach Relais, but their calls do not start | `CallSetupFailures15m` is 5 or more | 1–3 min after the fifth failure | On the control host, look for `call setup failed` in the `relais-control` journal or the support bundle, and read the line's `reason` in [the table below](#why-a-call-setup-failed). After a worker change, suspect the new worker first |
| `CapacityRefusalsAlarm` | New calls are refused with 503 `at_capacity`, because no worker that they may use has room below `WorkerCallCap`. Calls in progress continue | `CapacityRefusalMinutes` is 15 or more | 15–18 min after the first refusal; later when callers try rarely | In control's `/status`, compare `pool.demand` with `pool.worker_call_cap` and `pool.ready_workers`. If a worker is missing or draining, bring it back first. If long or forgotten calls hold the slots, end them. Otherwise you need more room: a higher `WorkerCallCap` needs a load test first, and this template has a fixed number of workers. If there is free room, your backend may ask for one full worker (`POST /calls?worker=`): stop doing that. Or control's create journal is full: read the `relais-control` journal |
| `AlertSignalMissingAlarm` | The probe or the control host is gone, so the other alarms see nothing | No `ProbeHeartbeat` for 6 minutes | about 7–11 min | Look at the control host's EC2 status. If it runs, read its support bundle, or run `systemctl status relais-alerts.timer` and `journalctl -u relais-alerts.service`. In the bundle's `processes` section `relais-alerts.timer` must show `ActiveState=active`; if it does not, run `sudo systemctl enable --now relais-alerts.timer`. `not installed` means that this host was created without alerts: see [Turn alerts on or off](#turn-alerts-on-or-off). If it does, look for lines with `relais-alerts:` in the `alerts` log: `publish failed`, `publish timed out` or `publish command unavailable` names the cause |

Reading a journal or restarting a service needs a shell on the host. The hosts have none by
default: create the stack with `EnableSessionManager=true` if you want one.

The times are calculated from the settings. They include up to one minute for the
next sample and one for the alarm's evaluation. Two fault drills on AWS, one with
v0.6.0 and one with v0.6.1, agree with them. Each value below is one measurement
in one small deployment. The time runs from the start named in the table, or from
the fault, to the alarm.

| Alarm | Measured |
| --- | --- |
| `ControlUnavailableAlarm` | 5.8–6.8 min, for three different faults |
| `NoReadyWorkerAlarm` | 5.9 and 6.4 min |
| `StoreRequirementAlarm` | 5.9 and 6.1 min |
| `RelayRedundancyMissingAlarm` | 15.6 and 15.7 min |
| `CallSetupFailuresAlarm` | 1.2 min after the fifth failure (v0.6.1 only) |
| `CapacityRefusalsAlarm` | 16.8 min after the first refusal (v0.6.1 only) |
| `AlertSignalMissingAlarm` | 10.8 and 10.9 min |

For missing data, CloudWatch also looks at a few older minutes, and AWS does not
publish how many. So one missed sample does not reset an alarm: three bad samples, one missing and
three bad again still fire ([missing data](https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/alarms-and-missing-data.html),
read 2026-12-23).

**Why these thresholds.** Normal operation must stay about two times below them.

- **6 minutes** is twice the longest wait that boot accepts for control to become
  ready, or for a worker's test call (180 s each, in `boot/ready.py` and `boot/worker_smoke.py`).
- **0 workers** cannot come from one worker replacement: both profiles run at
  least two workers.
- **15 minutes** for a relay is five times that 180 s. Calls continue meanwhile, so
  a relay restart does not need you.
- **5 failures** is more than one worker replacement can cause twice in 15
  minutes: with the default `WorkerCallCap` of 2, a lost worker has at most two
  setups in progress. With a higher cap, one lost worker can reach 5.
- **15 minutes** of refusals is 2.5 times the 6 minutes that a replacement worker's
  boot can wait (180 s for readiness, 180 s for its test call). The rest covers the
  time that AWS needs to notice the loss and start the instance; that time is not
  measured yet. A planned drain with a restart is shorter: the worker unit stops
  within 15 s, and the same 180 s limit is used for readiness. A worker that you keep
  drained for longer, while callers are refused, does fire the alarm.

**When refusals count as one period.** The time runs from the first refusal to the
latest one. It returns to 0 when more than 5 minutes pass without a refusal and a call
was placed in that time: there was room. When no call is placed at all, that limit is
15 minutes. So a short burst does not fire the alarm, and a few callers who are all
refused do. The probe counts only time that it observed: one sample adds at most 2
minutes, so lost samples can delay the alarm. A control restart does not reset the
time; a replaced control host starts it again.

**What missing data means for each alarm.** `AlertSignalMissingAlarm` treats it as a
failure, because silence is the thing it looks for. The other six keep
their last state (`ignore`): silence does not show that control, a worker,
a relay or the store failed, and it must not clear an alarm that is on. So a lost
control host gives one alert, not seven. For the first 15 minutes after creation, a
[warm-up](https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/alarm-warm-up.html)
keeps the missing-signal alarm quiet until its first six minutes of data exist.

**When the setup count is not known.** The probe keeps its own 15-minute history
on the control host, so a refused, lost or repeated publication loses and doubles
nothing. A count that reaches 5 is in at least two samples, so one failed
publication does not hide it; two or more in a row can. A control restart, a replaced control host or more than 15 minutes
without a readable control leaves a hole in that history. A restart can lose the
failures of up to its last minute. Until the hole is 15 minutes old,
`CallSetupCountKnown` is 0, the journal has the line `call setup count incomplete`,
and the probe leaves the counts out instead of publishing a zero. The alarm then
keeps its state. It still fires when the known failures alone reach 5. After a
shorter gap in reading control, failures count from the minute they are seen, so
they can stay in the count longer than 17 minutes.

**What these alarms do not tell you:**

- `CapacityRefusalsAlarm` does not fire when refusals are more than 5 minutes apart
  while other calls are placed between them, or more than 15 minutes apart when no
  call is placed. Workers that are full while nobody is refused raise no alarm.
- One good sample resets the count of bad ones. A control that fails and recovers
  every few minutes may not fire an alarm.
- With few callers, five failures in 15 minutes may never happen.
- No worker or no store also makes control unavailable, so two alerts can arrive
  for one cause. Start with the more specific one.
- If control's metrics are unreadable while its health answers, the worker, store,
  setup and capacity alarms keep their last state. Only `CallSetupCountKnown` shows it.
- Release 0.5.0 does not publish `StoreLeaseHealthy` or `CallSetupFailures15m`. With
  that release those two alarms stay in `INSUFFICIENT_DATA`, and a store outage
  shows as `ControlUnavailableAlarm` alone.
- A failed activation has no alarm. This template has fixed hosts and activates
  nothing.
- The probe is on the control host. It does not test the load balancer, DNS, your
  certificate or media from outside. The [scheduled test call](#scheduled-test-call)
  does, when you turn it on. [`relais-load check`](../../docs/check-calls.md) on your
  own scheduler does it from another network.

**Cost.** Two relays give 7 alarms, 9 custom metrics and one `PutMetricData` request
per minute; one relay gives 6 alarms and 8 metrics. Release 0.5.0 publishes three
metrics fewer. `CheckCallURL` adds one alarm, one metric, a log group and about 8,640
function runs in 30 days. See the [CloudWatch prices](https://aws.amazon.com/cloudwatch/pricing/).

### Scheduled test call

**Off by default.** One [run on real AWS](../../docs/guarantees.md#faults-that-raise-an-alarm)
passed on 2026-12-27 with v0.7.0: UDP media reached the relay and came back, and the alarm
named the failed step. AWS documents
[internet access for functions outside a VPC](https://docs.aws.amazon.com/lambda/latest/dg/configuration-vpc.html#configuration-vpc-internet-access)
(read 2026-12-24), but we found no AWS page that promises UDP to a public address and
back. If AWS blocks it, every run fails at step 5.

With `CheckCallURL` set, a small Lambda function places one real audio call to your
public URL every 5 minutes. It runs [`relais-load check`](../../docs/check-calls.md)
from the release archive that `ArchiveSHA256` pins, and publishes the metric
`CheckCallFailedStep`. `CheckCallAlarm` uses the same destination as the other alarms.

**Turn it on.** First make your DNS name work. Then update the stack with
`CheckCallURL=https://calls.example.org/calls`, and pass
[every other parameter again](#connect-or-change-a-destination). **The function sends
the signaling token to this host**, so check the name. With an unchanged template, no
host and no other resource changes. The alarm is quiet at first: for about 20 minutes
when the runs report, and for about 30 minutes when they do not. Its first message can
be healthy (`OK`) or a failure (`ALARM`). **Without `AlertEmail` or `AlertTopicArn` no
message arrives**: look at the alarm in the CloudWatch console.

**Turn it off.** Update the stack with an empty `CheckCallURL`. This removes the
function, its role, schedule, alarm and log.

It needs all of these:

- **A `ReleaseVersion` newer than 0.6.0.** Release 0.5.0 has no `check` command, and the
  one in 0.6.0 cannot place a call through the load balancer. The template refuses both
  together with `CheckCallURL`. **Before a rollback to one of them, first turn the test
  call off**, with an empty `CheckCallURL`.
- **`EnableDefaultAlarms=true`.** The template refuses `CheckCallURL` without it. For a stack
  [created with `false`](#turn-alerts-on-or-off), run the command yourself.
- **A certificate that public clients trust.** A self-signed certificate that you
  imported into ACM always fails at step 3. For that, run the command yourself with
  `-signaling-cert`.

The alarm fires when 2 of the last 4 runs report a failure. The message shows the numbers
of the failed runs:

| Number | Step | Look at |
| --- | --- | --- |
| 1 | `dns` | Your DNS record |
| 2 | `connect` | The load balancer and its security group |
| 3 | `certificate` | The certificate's dates, names and issuer |
| 4 | `create` | The other alarms, the token, and the `relais-signal` journal |
| 5 | `udp_path` | Both relay hosts and UDP 24780 |
| 6 | `encryption` | The `relais-worker` journals |
| 7 | `media` | The agent |
| 8 | `hangup` | The `relais-signal` and `relais-control` journals |
| 9 | none | **The check itself did not work. This is no proof of an outage.** For example, GitHub did not serve the archive |

0 is a pass. -1 means that the deployment was full: `CapacityRefusalsAlarm` reports that,
and this alarm does not count it. A message without a number means that no run reported.
The cause of a failed run is in the log group: see the stack's `CheckCallLog` resource,
which keeps 14 days. The log has the check's [result line](../../docs/check-calls.md#result)
with its `reason`, or for number 9 often only a line that starts with `not checked:`. It
never has the token. A run that crashes, or that AWS stops at its 240-second limit, can
leave no line and no metric.

The alarm fires about 6 to 12 minutes after a fault starts. This is calculated, not
measured. One failed run does not fire it.

**Runs that do not report are different.** The 2 of 4 rule does not hold for them. When all
runs stop, the alarm fires, but later. When a few runs are missing and the next ones pass,
it may not fire at all, because CloudWatch
[uses older samples first](https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/alarms-and-missing-data.html).

**What a pass means.** With the default `echo` worker, the call's own audio came back.
With a custom worker or another agent, the check uses `-expect connected`: UDP and
encryption work, and **media is not checked**. To check an agent that speaks first, run
the command yourself with `-expect audio`.

**Know these limits:**

- **It looks from inside AWS.** It uses your public name and addresses, but it does not
  see internet routing faults, and an outage of the region can stop the check too.
- **It is a normal call.** It counts in usage and call metrics. It needs a free call slot
  for a few seconds. On a full pool, its refused calls alone can fire `CapacityRefusalsAlarm`.
- **It wakes an idle deployment** and prevents an idle stop while the call lives. This
  template has fixed hosts, so it matters only if you add scale to zero.
- **A paid model costs model time on each check:** about 8,640 calls in 30 days.
  AWS can deliver a run twice, which places a second call.
- One call uses one worker and one relay. A pass says nothing about the others.

### Why a call setup failed

Control writes one line for each failed setup that it counts,
with a fixed reason and the worker's name:
`warning: call setup failed reason=create_failed worker="…"`. Equal lines appear at most
once per second; `left_out=N` at the end counts the ones that the last second left out.
The lines hold no offer, key, call ID or error text.

| Reason in the `relais-control` journal | Meaning |
| --- | --- |
| `create_failed` | The worker could not start the call. Read that worker's journal or support bundle: `session create failed` gives its own reason, below |
| `unsupported` | The worker refused the offer. Signaling refuses offers that no worker supports before control counts them, so look at this worker's own limits: for example, a model bridge needs Opus audio |
| `draining`, `capacity` | The worker was draining, or its table of recent creates was full |
| `not_sent` | Control could not hand the call to the worker, or the worker refused control's authority |
| `expired`, `conflict` | The attempt or its answer was too late, or it was for another worker process or offer |
| `recovered` | The worker died, or its reply was lost and the call then changed worker. The caller got no answer from this attempt |
| `not_admitted` | No worker ever got the call. Control knows this only after the attempt has expired, so the line can come more than six minutes late |
| `relay_unsupported`, `relay_confirmation` | The worker does not support the relay change that the caller asked for, or control could not confirm it |
| `ended_by_control` | An earlier request or control process decided to end the call. If it was cut off before it wrote its own line, the cause is not known |
| `call_ended`, `answer_size` | The new call ended or changed owner before the answer, or the answer was empty or too large |

| Reason in the `relais-worker` journal | Meaning |
| --- | --- |
| `store` | The worker could not write to the session store: check its network path and store credentials |
| `agent` | The agent could not start or save its first state |
| `carrier`, `carrier_timeout` | The TURN server refused the allocation or its permission, or did not answer in time. The call then waits for the media host, and control does not count a failed setup |
| `no_carrier_candidate` | The offer had no address that TURN can reach |
| `too_many_carrier_peers` | The offer's usable UDP candidates named more than 8 public IPv4 addresses |
| `relay_unsupported` | The worker does not have the relay slot that control chose, or its store cannot record it |
| `not_ready`, `closed` | The worker had no link to control, or was stopping |
| `internal` | Another failure inside the worker |

### Connect or change a destination

CloudWatch sends a message only when an alarm changes state. An update
[leaves the state unchanged](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-cloudwatch-alarm.html)
(read 2026-12-23). So an alarm that fired before you added a
destination or opened the confirmation link **does not send its message again**.
Right after you connect a destination, look at the stack's alarms in the CloudWatch
console, or list the ones that are on:

```sh
aws cloudwatch describe-alarms --alarm-name-prefix "$STACK_NAME-" --state-value ALARM \
  --query 'MetricAlarms[].[AlarmName,AlarmDescription]' --output text
```

An empty answer means that no alarm is on now. An alarm in `INSUFFICIENT_DATA` is
not in this list and is not healthy either: it has no data yet.

`AlertEmail` is masked (`NoEcho`), so stack descriptions show asterisks. People who can read
the topic's subscriptions still see the address. **Every update with
`update-stack` or a change set must pass `AlertEmail` again**, either the address or
`ParameterKey=AlertEmail,UsePreviousValue=true`. When an update leaves the
parameter out, CloudFormation
[uses the template's default](https://docs.aws.amazon.com/AWSCloudFormation/latest/APIReference/API_Parameter.html)
(read 2026-12-23), which is empty: that removes the topic, and nobody is notified. Never
pass the asterisks as the value. The same rule applies to
`AlertTopicArn` and to every other optional parameter. `aws cloudformation deploy` is
different: it [keeps the value of a parameter that you leave out](https://docs.aws.amazon.com/cli/latest/reference/cloudformation/deploy.html).

### Turn alerts on or off

Choose `EnableDefaultAlarms` when you create the stack. A host reads its boot
files once, at its first boot, so a later stack update cannot start or stop its probe.

- **Updating a stack from an earlier template:** set `EnableDefaultAlarms=false`.
  Its control host has no probe, so the missing-signal alarm would fire after its
  warm-up and stay on. The same applies to a stack created with `false`.
- **Turning alerts off later:** the update removes the alarms, topic and permission. The
  probe stays on the host and each publish is refused, which leaves one journal line a minute.
  `sudo systemctl disable --now relais-alerts.timer` on the control host stops it.
- **No alert setting replaces or restarts a host.** These settings change only host metadata,
  never `UserData` or another instance property. `tests/alarms-test.py` compares them.

You can [add or change a destination](#connect-or-change-a-destination) at any time:
this changes only the alarms' actions and the topic.

If the alert timer cannot start at boot, the boot log says `timer did not start` and
the host continues: a monitoring problem never rolls back a working deployment. The
missing-signal alarm reports it.

## Failure reporting

Failure reporting is **on by default**. Control on the control host writes one
`failure-report` line to its journal for each failure class it detects. A line
holds only versions, a failure class, timings and a random number: never media,
transcripts, agent state, IP addresses, names, keys or error text. **With a
`ReleaseVersion` of 0.7.0 or later, control also sends each report to the Relais
project.** [Failure reporting](../../docs/install.md#failure-reporting) lists every
field and class, and what the project stores.

To keep reports in the stack, create it with `FailureReport=log`. With
`FailureReport=off`, control makes no reports. A host reads the parameter only
when it boots for the first time, so a stack update changes it for a replaced
control host and not for the running one. Release 0.5.0 has no failure reporting
and ignores the parameter; 0.6.0 and 0.6.1 never send to the project.

To stop reporting on a running host, without a restart, create
`/etc/relais-failure-report-off` on the control host; reports stop within one
second. Delete it to resume. This needs a shell on the host, for example a Session
Manager session with `EnableSessionManager=true`. A replaced control host does not
have this file, so also update the stack with `FailureReport=log` or `off`.

## Support bundle

Each host writes its own [support bundle](../../docs/install.md#support-bundle):
one text file with secrets and keys removed. It keeps addresses, hostnames,
worker names, call IDs and error text. The hosts have no shell by default, so
this needs `EnableSessionManager=true`. Open a Session Manager session on each
host and run the program installed there with `sudo`. The command reads
`/run/relais` only to remove those secret values. Without root, or before
`relais-prepare` has written this host's secret files, it writes nothing.

Run the line for the host, then read the file it names. `/root` keeps the
bundle private to root:

```sh
sudo /opt/relais/bin/relais-control support-bundle -o /root/relais-support.txt  # control host (lean: also signal)
sudo /opt/relais/bin/relais-relay support-bundle -o /root/relais-support.txt    # each relay host (relay and standby)
sudo /opt/relais/bin/relais-worker support-bundle -o /root/relais-support.txt   # each worker host
sudo /opt/relais/bin/relais-signal support-bundle -o /root/relais-support.txt   # resilience signaling host
sudo cat /root/relais-support.txt
```

The command never overwrites a file: move or delete the old bundle before the
next run. Only the control host's bundle has control status, failure events
and the store view. Read the file, then copy it out of the session. A custom
worker built from an older `workerapp` has no `support-bundle` subcommand.

## Operation, restart and deletion limits

Both profiles have two always-on relay hosts with separate stable public
addresses, one in each AZ. Each host has its own active relay and same-host
standby. The supported failure domain is **one relay host lost at a time**,
while its calls' workers, control, signaling and store remain available.
Relay-change-capable callers recover through the surviving relay, with the
unchanged 5 s relay-loss budget. A call whose relay and worker both die is
still lost. This does not claim survival of an entire AZ failure or simultaneous
relay-host failures. Callers without relay-change support still lose the call.
Media is UDP only, with no TURN or TCP/TLS fallback. Lean control and signaling share a
failure. One surviving worker leaves no destination for a further move.
Demo/test registration and SRTP diagnostics are disabled. Boot and service logs
record outcomes; there is no ALB access log or WAF sampled-body log in this slice.

### Free relay-host-loss rehearsal

`make operator-rehearsal-run` adds a tested-head relay-loss procedure after the
four pinned-release gates and the head-caller comparison. The v0.3.4/v0.3.5
comparison uses the fixed-worker template from `d6e8e00`. Part R boots v0.4.1
servers with the R2 template from `f9c037c`, which installs nftables on both
relay hosts. Each rehearsal reads its boot scripts and units from the same
commit as its template. The head container boot test renders the current
worker group with binaries built from that checkout.

The added procedure runs `crash-run -topology=netns -relay-loss-netns -runs=1
-after=5s -relay-loss-report=FILE` with the prebuilt tested-head binaries. CI
passes the pinned Redis executable path explicitly through sudo; it never starts
a system Redis service. It
starts eight live audio/video calls, then drops **all INPUT and OUTPUT** traffic
in one relay host's owned namespace. This cuts off caller media, private worker
legs, control and store traffic while the relay process stays alive. The second
relay stays reachable. The procedure restores the network and checks the old
relay fence, decryption failures and duplicate packets.

`report.json` records `relayLoss.completed`, a sanitized `failedPhase` on failure,
and each call's ordinal, `gapNs`, `recoveryGapNs` and `recovered`.
`recoveryGapNs` is a conservative upper bound from the last caller media
before loss to both decodable video and advancing audio RTP after the observed
relay commit. It is absent when recovery was not observed. `gapNs` is the maximum of that recovery gap and the call's worst
observed media gap on either track, including trailing silence when the
procedure finishes. The 5 s grade applies to this maximum, so a later stall
still fails even when the initial recovery was fast. The step summary prints
both gaps and the 5 s grade. Every call
must recover within 5 s, and the whole procedure must complete. Missing or
unknown evidence fails. Operational waits get 2x margin (10 s to observe
recovery); the product threshold stays 5 s. The added child has a 3-minute
outer limit. This is a Linux/sudo namespace rehearsal; Mac unit tests cover
report grading and command wiring. Real netns execution and AWS host loss are
separate evidence. The rehearsal does not prove the 60 s consent threshold.

Every application unit restarts on failure; the reason differs by role:

| Unit | Failure policy | Reason |
| --- | --- | --- |
| Worker | `Restart=on-failure`, five-second delay | Restore the fixed endpoint after a process crash or failed startup store check. |
| Control | `Restart=on-failure`, five-second delay | Its predecessor has exited. The successor waits for its store lease and reconciles saved state before accepting mutations. |
| Signaling | `Restart=on-failure`, five-second delay | Restore the frontend. Call ownership and recovery remain with control. |
| Relay and standby | `Restart=on-failure`, five-second delay | Replenish the standby after a takeover. A restarted relay waits behind the live lease holder under ADR 0004's fencing. |

The restarting units disable the start-rate limit. Every retry waits
five seconds; a temporary store outage must not exhaust retries and leave
the service down. This is a fixed five-second delay with unlimited retries.
The explicit `ImageId` parameter does not pin a minimum systemd version of 254,
so the units do not use `RestartSteps` or `RestartMaxDelaySec`. A flapping
worker is re-admitted each cycle; there is no quarantine.
`RestartPreventExitStatus=243 78` keeps credential and launcher refusals failed
for operator repair. Code 243 is the service manager's `EXIT_CREDENTIALS`:
credential setup failed before the application started. Code 78 (`EX_CONFIG`)
is the launcher's explicit unknown-component refusal. `relais-relay` also exits
78 for refusals that a restart cannot fix: a standby without a host identity,
a foreign or unverifiable lease scope, invalid relay settings or lease timing,
a missing or invalid Redis endpoint, a malformed socket address and a name the
resolver reports as nonexistent.
Any other resolver error, such as a timeout or a refusal, exits 1 and retries.
These codes are distinct because code 2 also covers Go panics and argument
errors. Codes 1 and 2 remain retryable; code 1 includes temporary startup store
failures. A malformed command-line flag still exits 2 and retries.
Boot-only download, preparation and readiness scripts have their own failures;
their exit codes are not application-unit restart exclusions.
A clean exit or explicit service stop stays stopped. Enabled services start
again on host boot after credential preparation succeeds.
During store failover, worker/control exits restart; takeover stays visible.

Both relay units restart into a waiting relay. The plain primary and the
`-standby` relay run the same ADR 0004 lease observation: while another relay
holds a live lease, a restarted relay does not claim, signal or bind. It claims
only after verified holder exit or a full TTL of observed staleness, then
fences, activates and binds as before. After a standby takeover, the fenced
primary's unit restarts it five seconds later as the new waiting relay. A
second relay fault is then survived in the same way, and the next restart
replenishes the standby again (#669). Every relay host, including `relay-two`,
installs and enables both units, so each is replenished the same way. A relay
that stays alive behind a control cutoff does not exit, so it is not
restarted. A fault during the five-second delay,
or on a host lost entirely, still has no standby. A restart can race a
takeover only through the store's atomic claim, so one relay wins and the
other keeps waiting. A clean exit or explicit stop, including every operator
`relay-stop`, `relay-stage`, `relay-replenish`, `relay-loss-stop` and
`relay-start` step, does not restart.
Control restarts read previously registered worker names and addresses
from the fenced store, using the same store namespace and encryption key. They use the existing
[control restart](../../docs/deploy.md#control-restart) reconciliation gates.
Worker recovery does not wait for a restarted worker: calls on the dead worker
follow the existing crash takeover path. After that recovery settles, a fresh
worker at the same name and address rejoins automatically and receives new
calls. The existing rejoin challenge fences any stale installed sessions.
HTTP status and heartbeats identify each worker process. A changed instance
starts crash takeover even if control missed the outage. The new process stays
ineligible until recovery and the existing rejoin acknowledgement finish.

Automatic machine recovery is the platform default for all hosts on supported
instance types. All worker machines reference `WorkerRecoveryTemplate`, which
makes `MaintenanceOptions.AutoRecovery=default` explicit for workers. It
recovers an underlying machine/system failure. Recovery keeps the instance
identity, private addresses and any assigned public addresses. Preview workers
have private addresses only;
recovery does not add public addresses. The original enabled services start
on the recovered machine. Recovery is subject to platform detection, supported
failure conditions and available capacity; it has no fixed completion bound.
Custom instance types must support this recovery mode.

The worker group spans both private subnets. Its minimum, desired and maximum
counts are identical (two for lean, three for resilience). EC2 health checks
let the group replace a terminated or permanently failed instance. Boot uses
the assigned private interface address for the media socket and the name
`worker-<private-IPv4-with-dashes>`. A replacement announces its name to control.
Control verifies the deployment credential and polls the advertised HTTP port
on the peer's address before it admits the worker. A process restarting on the
same address keeps its name and follows the existing takeover and rejoin rules.

A shared credential lets the group boot a replacement without pre-provisioning
a machine identity. Every holder can register a new name. To revoke a worker,
isolate the host and remove its access to new secrets, rotate the deployment
credential, then refresh the control and surviving worker processes from the
secret store in a coordinated maintenance window. Restarting control closes
existing links. Workers that present the previous credential are refused.

**Paid replacement drill (pending).** Start a media call, record its owner and
the group's size, and terminate the owning instance while preserving desired
capacity. Check that the established call recovers on a surviving worker.
Without editing control or starting a machine manually, observe a replacement
instance at a new private address, its authenticated registration and eligible
relay pairs. Place a new call on that worker, verify returned media and hangup,
and confirm the group returns to its original size. Record the instance
identities, registration and call outcomes, and recovery times.

Also test a zone returning to service while a healthy worker in the other
zone owns a live call. Record Auto Scaling activities, instance IDs, zone
placement and uninterrupted media for that call as the group rebalances.
EC2 health replacement and zone rebalancing are separate events. The
template has no application drain hook for a healthy worker selected by
AZRebalance. Record whether the activity selected a healthy owner and whether
the call moved or required crash recovery.

Choose `Profile` at creation; changing it later is unsupported because host IPs
are fixed. This template is for **initial creation**: changing release metadata does not
implement a worker drain, safe replacement, cloud-init replay, or rollback.
Do not treat a stack update as a live rollout. Keep the store namespace, secrets
and relay address stable. Snapshot-key rotation requires compatible migration;
signaling-token rotation requires a coordinated signaling restart. There is no
rotation implemented by stack updates. Use the offline release gate below for an
operator-controlled live rollout; it does not automate the CloudFormation change.

### Local repeated-crash drill

Build the existing binaries, then use a dedicated loopback test store:

```sh
make build
./bin/crash-run -worker-restart -runs=3 -after=1s \
  -redis=127.0.0.1:16453
```

This uses a local child-process supervisor, with the same five-second failure
delay and clean-exit stop policy as the worker unit. It requires no systemd.
The same worker is crashed repeatedly at fixed HTTP and media addresses.
Each cycle requires takeover to the surviving worker before the restart delay
ends, automatic re-admission, ordinary new-call placement on the returning
worker, and clean audio on both calls after the crash. The supervisor observes
only child exit; it never sends a replace request or coordinates with control.
`WORKER_RESTART` rows record each cycle's process IDs and audio packet counts.
The final `PASS` requires every cycle. A short drill does not prove the existing
60-second consent gate, systemd behavior or machine recovery.

`./bin/crash-run -relay-replenish -runs=2 -after=1s -redis=127.0.0.1:16453`
runs the relay counterpart. It reads `Restart=` and `RestartSec=` from
`deploy/aws/units` (`-relay-units` selects another directory), so reverting
the units to `Restart=no` makes the drill fail. Both relay units run under that
supervisor model at fixed addresses. One live call takes two relay SIGKILLs in
a row. After each takeover the killed relay's restart must log
`RELAY_LEASE_WAIT` naming the active relay as holder, then wait for three
lease TTLs without readiness, exit or a change to the active relay's instance
and epoch. The second fault is then taken over by that restarted relay.
`RELAY_FAULT` and `RELAY_REPLENISHED` rows record process IDs, epochs and
timings. The caller's longest media gap, measured from the first fault, must
stay under 1 s, with no reconnects, decryption failures or duplicates.
Grading requires retained pre-fault media on both tracks, and `-after` is
limited to 90 s so both faults stay in the caller's two-minute history.
`TestRelayReplenishProcessDrill` (opt-in with `RELAIS_TEST_RELAY_REPLENISH=1`)
also runs the former `Restart=no` policy with the same fault spacing; the
second fault leaves no relay.

Preview HTTP workers rejoin through the heartbeat token acknowledgement.
`TestHTTPWorkerRestartDuringControlDowntimeRequiresTakeover` covers a missed
crash, takeover and that HTTP rejoin path. The separate
`TestReturningWorkerAtSameAddressReceivesNewCallsAfterTakeover` pins the
dial-out `Replace` path.
`TestWorkerRestartSupervisorRetriesFailureAndStopsOnCleanExit` checks failure
retry and clean-stop behavior. The opt-in `TestWorkerRestartProcessDrill` runs
two real-process cycles with `RELAIS_TEST_WORKER_RESTART=1` and a dedicated
`RELAIS_TEST_REDIS_ADDR` after building the binaries.

The operator rehearsal's deliberate worker faults test takeover while the
worker stays down. Before SIGKILL, the driver installs a runtime-only
`Restart=no` drop-in and verifies the effective policy. It keeps that override
through takeover and consent checks. Explicit `worker-start` removes only that
drop-in, verifies its absence from `DropInPaths`, and starts the worker with
the installed unit's restart policy. An unconfirmed fault does not trigger
automatic restoration. This preserves the crash signal
and its timing bracket; it does not turn the fault into a graceful drain. Normal
service operation and the repeated-crash drill retain automatic restart.

### Compatibility gate before upgrade or rollback

Every new release archive includes `compatibility.json` and `relais-compat`.
The archive SHA-256 authenticates this manifest together with its binaries when
compared with an independently reviewed release checksum. Boot checks required
members, manifest version/platform and every binary's linked version/full commit
before installation or service start. Pre-manifest releases are refused; there
is no inferred support for v0.2.0. For #251, use two builds from main that both
carry manifests.

Before **any** drain, process stop, replacement or new standby launch, collect
`pool.json` offline. A live inventory collector remains a follow-up. Required fields:

| Field | Operator source |
| --- | --- |
| `inventory_version: 1`, `complete: true` | Attest that the inventory covers every process in this pool, including active **and** standby relay, all workers, control and signaling. Unknown/unreachable inventory is a refusal. |
| `target_worker_profile` | Reviewed target service arguments: `legacy` with new split admission off, `split` with it on, or `model-bridge` when every worker registers a model bridge. This is not proof that old v10 calls disappeared. |
| Each participant's unique `name` and `role` | Fixed stack host/service inventory and installed unit definitions. Role is `worker`, `relay`, `control` or `signal`; name each relay process separately. |
| `profile` | Installed arguments/configuration: worker `legacy` or `split` from `-agent-split-checkpoints`, or `model-bridge` when the worker registers a model bridge; other roles `default`. Read configuration without exposing credentials. |
| `default_budgets` | For workers, attest `true` only when snapshot size/rate/burst and move-memory settings retain the defaults for that profile. Overrides or unknown settings refuse; their compatibility needs separate evidence. Other roles use `false`. |
| `version`, `commit` | Run that installed binary with `-version`. Commit must be the full SHA and must match its manifest. Do this on each host; cached control status does not report build identity. |
| `archive_sha256` | Original independently verified release checksum/install record for that host's archive. |
| `manifest` | Embed that installed `/opt/relais/bin/compatibility.json` JSON object. |
| `agents` | Each worker's configured registration names, including `echo` for the standard preview; other roles use `[]`. A custom build needs a reviewed manifest with registration identity, declared limits and readable/writable app schemas. Unknown custom agents refuse. |

The envelope is `{"inventory_version":1,"complete":true,"target_worker_profile":"legacy","participants":[...]}`.
Each participant has `name`, `role`, `profile`, `version`, `commit`,
`archive_sha256`, `agents`, `default_budgets` and the embedded `manifest` fields listed above.
All participants must use the target archive's OS/architecture; heterogeneous
platform rollout is outside this first checker.

Verify/extract the target archive into a staging directory. Using its CLI:

```sh
./staged/relais-compat preflight --running pool.json \
  --target staged/compatibility.json --operation upgrade > upgrade-verdict.json
# For rollback, collect a fresh inventory and name the older target:
./staged/relais-compat preflight --running pool.json \
  --target older/compatibility.json --operation rollback > rollback-verdict.json
```

Exit zero and `allowed:true` authorize only the compatibility portion of the
reviewed plan. A refusal exits nonzero with a typed code/reason and emits no
steps. The CLI makes no network or process changes. Do not continue after a
refusal. Serialize the operation and re-collect/recheck after any inventory,
release, agent or configuration change; this gate is not runtime peer enforcement.

The checker evaluates every intermediate state. Upgrade replaces workers first,
then relay (including standby), control and signaling (ADR 0009 also permits
control before relay). Rollback reverses the role order: signaling, control,
relay (including standby), then workers. Keep the newer workers until the
coordination processes have reverted, and follow the emitted order. Every reader must decode and continue the existing state/lifecycle and
new writes; disabling split admission does not make v10 safe for a v9-only target.
All state-reading/mutating participants must have full v10 reader, writer and
lifecycle support **before** activating new split calls (ADR 0012 §4). Do not
activate split admission while rolling the bridge for the first time.

After the gate, freeze admissions and confirm survivor capacity. Apply the
per-role procedures below in the emitted upgrade or rollback order. Lean rollout
requires existing load to fit one worker and has no protection from a further
worker failure; refuse the rollout before any change when capacity is
insufficient. If a target process does not start or become ready, stop it.
Restart that slot on the release it ran before: for a worker, first wait until
control reports it `dead` and call `/private/workers/{name}/replace` again; for
a failed relay successor, start the previous relay on the same addresses. Then
roll every other process back to that release with a fresh inventory and
preflight before each step. The release pair drill proves this return for
workers, the standby and active relay, and control. Pre-drain one worker while
it stays running; verify local sessions, authoritative ownership, reservations
and pending transfers are empty. Then stop it, wait until control reports `dead`,
`recovering=false` and zero old calls, call `/private/workers/{name}/replace`,
and start/rejoin that address. Repeat one worker at a time. Stage a compatible
relay standby, stop the active process, verify the successor epoch/routes, then
replenish standby. Replace control only after its predecessor exits and wait
for reconciliation readiness. Keep namespace, keys and relay addresses stable.
These steps retain the existing drain/rejoin/relay safety rules; the compatibility
CLI does not execute or prove them.

Supported versions come from `scripts/release/compatibility-policy.json`: the
newer release explicitly lists its tested peer versions and the oldest live peer
and rollback target. `self` is stamped to the archive version. The initial policy
permits only the same immutable build. Before shipping a second supported release,
record the tested older version and floors in that policy, run both upgrade and
rollback tests, and regenerate `scripts/release/compatibility.json`. A floor alone
never authorizes an unlisted version; semver proximity supplies no evidence.
`0.0.0-dev` templates/manual CI artifacts can carry that policy but cannot
authorize a live rollout. Stamp each build with its own real release version, no
older than the floors. For example, main nominates
`tested_peers: ["0.5.0", "0.6.0", "0.6.1", "0.7.0", "0.8.0", "0.9.0", "0.10.0", "self"]`
with both floors at `0.5.0`, so the next release may run beside and roll back to v0.10.0,
v0.9.0, v0.8.0, v0.7.0, v0.6.1, v0.6.0 and v0.5.0 and nothing older.
Regenerate the template, then build and test that candidate
pair in both directions before publishing or using its allowed verdict, with the
[release pair drill](../../scripts/release/README.md#release-pair-drill) as the required evidence. Without
this policy change, two different main builds refuse with `unsupported_pair`.
Nominating a peer records a compatibility claim; it is not test evidence.

Contributor contract updates: private HTTP fixtures include real registered
routes, decoder types, query names (`worker`, `to`, `agent-session`), status codes,
failure codes, and anonymous error bodies. Bump `privateapi.ContractVersion`, then
run `RELAIS_UPDATE_HTTP_GOLDEN=1 go test ./internal/privateapi -run TestPrivateHTTPContractGolden`.
Keep previous versioned fixtures. Redis script discovery follows the transitive
imports of `relais-worker`, `relais-control`, `relais-relay` and `relais-signal`,
including all non-test Go files across build tags. Diagnostic binaries such as
`relais-load` are excluded unless imported by a component. `redis.NewScript`,
`Eval`/`EvalSha` and `EvalRO`/`EvalShaRO` calls are inventoried; raw `Do`/`Process`
script/function commands refuse. Unresolved
dynamic scripts fail generation. Run `RELAIS_UPDATE_STORE_GOLDEN=1 go test ./pkg/sessionstore -run TestStoreScriptContractGolden`
to refresh SHA entries. Bump the store contract version, or record a reviewed note
in each changed entry that persisted state **and wire behaviour** are unchanged.
Redis key and UDP frame changes require their own version bumps and versioned
fixtures (`RELAIS_UPDATE_KEY_GOLDEN=1` and `RELAIS_UPDATE_UDP_GOLDEN=1` on the
corresponding contract tests). Regenerate with
`go run ./scripts/release/compat generate --output scripts/release/compatibility.json`,
then run `go run ./scripts/release/compat check --base BASE_COMMIT`.
The unfiltered CI compatibility job is part of the required `build` aggregate.
Manifest schema 2 adds key-layout and UDP contracts; unknown newer manifests
refuse as `unsupported_manifest`. Use the target archive's CLI. Binary identity
reads have a 10-second deadline per binary before installation can proceed.

Rollback applies the same check to a fresh running inventory. It conservatively
retains formats that running builds can continue, even with new admission off.
If the [scheduled test call](#scheduled-test-call) is on, set `CheckCallURL` to empty
before a rollback to 0.6.0 or 0.5.0: the template refuses them together.
The checker refuses a rollback across an unreadable state format or incomplete lifecycle;
CloudFormation rollback cannot undo agent working/history writes. There is no
downconversion, truncation, stale legacy checkpoint fallback or force flag. Going
farther back requires a separately verified empty incompatible pool and its own
procedure; this initial live checker cannot certify that exception.

For contract maintenance, bump `sessionstore.ScriptContractVersion` for an
incompatible script/store change. A script-only optimization may instead update
its SHA golden with a new note explaining why persisted tuples are unchanged
(ADR 0012 #238). Bump `privateapi.ContractVersion` and add a new versioned
request/response fixture when the private HTTP fixture changes. Generate and check:

```sh
go run ./scripts/release/compat generate --output scripts/release/compatibility.json
go run ./scripts/release/compat check
```

CI compares the manifest with production version values and goldens, checks
contract evolution against the PR base, and checks all four packaged archives.
Golden payload tests cover production request/reply types and endpoint inventory;
there are no whole-source fingerprints. The existing v10/header literals are
read at their specific encoding sites without changing runtime behavior.
Free tests establish offline decisions and boot refusal; loaded AWS upgrade,
rollback, capacity and managed-store durability remain **NOT-RUN** until separately
approved acceptance evidence is recorded.

`DeletionPolicy: RetainExceptOnCreate` and `UpdateReplacePolicy: Retain` protect
the store, its subnet/security groups, all six secrets and both relay Elastic IPs.
The retained store also requires its VPC, two private subnets, three ACL users,
user group and parameter group, so these dependencies use the same policies. Component
security groups, standalone ingress/egress rules, EC2/root volumes, ALB/WAF, public subnets,
NAT gateways and NAT addresses are deleted. Owner access to the retained store
must be deliberately restored after its component rules disappear.

A rollback of the operation that initially created a resource deletes it rather
than leaving empty retained resources and same-name user IDs. This includes a
create that fails its boot signal. Verify rollback actually finishes; failed
AWS deletions still require operator cleanup. After a successful stack is later
deleted, retained resources leave stack management and keep costing money:
Valkey, secrets, relay IPv4 and snapshots remain billable. Replacement can retain
old and new copies. Each such retained store also keeps one VPC and its private
subnets, consuming regional VPC quota. Inventory retained resources before
retrying or deleting. A new stack with the same name will collide with retained
user/group IDs; use a new name or deliberately remove/import the old resources
after reviewing recovery needs. Stack deletion is not a cost cap. See
[AWS DeletionPolicy](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-attribute-deletionpolicy.html),
[UpdateReplacePolicy](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-attribute-updatereplacepolicy.html)
and [user group lifecycle](https://docs.aws.amazon.com/AmazonElastiCache/latest/dg/Clusters.RBAC.html)
(read 2026-10-20).

Four explicit `/32` subnet CIDR reservations protect the fixed component
addresses before EC2, ALB, NAT or store interfaces are allocated. Every interface
consumer depends on their creation. They reserve only automatic allocation;
explicitly supplied host addresses can still use them. See
[AWS subnet reservations](https://docs.aws.amazon.com/vpc/latest/userguide/subnet-cidr-reservation.html)
and [CloudFormation reservation properties](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-ec2-subnetcidrreservation.html)
(read 2026-10-20).

## Free CI and local evidence

[deploy-template.yml](../../.github/workflows/deploy-template.yml) runs on PRs
and pushes to `main` touching this directory, its workflow, `cmd/**`, `pkg/**`,
`internal/**`, `go.mod` or `go.sum`, and by manual dispatch.
It has no AWS credentials, SDK credential setup, cloud API calls or cloud spend.
Actions use immutable commit SHAs. Tools are pinned: Python 3.12.12,
cfn-lint 1.57.2, ShellCheck 0.11.0,
Go 1.27.4 and Redis 7.0.11. Downloaded validator/Redis archives have SHA-256
checks; all Python requirements are hash-locked (`pip --require-hashes`). Unit
verification uses the runner's own `systemd-analyze` and logs its version. Expected total wall time is about 5–8 minutes, not a
measured hosted result.

The template job lints both regional schemas, checks public/private paths,
IAM scope, secrets, IMDSv2, disks, retention, synchronous durability and the no-eviction
parameter group. It resolves both profiles, both architectures and SSM off/on. Each
default alarm runs against probe samples of its failure and of normal operation, through an
offline copy of CloudWatch's documented evaluation rules. The scheduled test call's function
runs with a local archive, a stand-in `relais-load` and fake AWS clients. Named unsafe template
and restart-policy mutations must fail. Embedded boot-file parity, shell lint
and unit verification are separate checks.

The boot job installs no Redis system service. Six owned local Redis Cluster
processes use free client/bus ports, avoiding 6379, 7000–7005, 9101 and 9201.
It applies the template's exact per-role ACLs with a separate test-only admin.
The Go #190 fixture requires `testing.T` and has no CLI; this Python-only test
follows its six-node/port-reservation design without editing Go code. Redis
replication remains asynchronous in this local fixture; it cannot prove AWS
synchronous durability. Store TLS compatibility is covered by #190's separate
TLS/Cluster CI lane; this boot test uses loopback plaintext Redis.

A local HTTP server supplies the archive, and a local file supplies fake
secrets behind a fake AWS CLI. A wrong digest must stop the **real UserData
loader** before any service starts and send a failure signal. Valid boot sends
success, checks each host role image and uses a minimal tool PATH. Linux then runs the shipped units
with test-only path/address drop-ins and the real hardening settings. It then
causes four host faults: both units of one relay host stopped, both workers
stopped, control stopped, and control's packets to the store dropped by a packet
filter. A `systemd-run` timer, armed before each fault, must undo it with no other
help: its own service must succeed, every stopped unit must have started after it
ran, and control must be `serving` with its store lease and both workers able to
take calls. For the workers the undo first calls `/private/workers/{name}/replace`,
because a stopped worker stays marked as draining. During the store fault the filter
must have dropped packets and control's store lease gauge must be 0. Cleanup stops
every undo timer and removes the filter, also after a failure. Then the test stops
the shipped `relais-alerts.timer`, with the probe in dry-run mode, and the real
support bundle must show the stopped timer. After that, a real
`relais-load` caller authenticates through signaling and runs a ten-second
audio call. The primary is killed after live routes are persisted; the standby
must restore those routes and forward at least 50 more packets before the call
ends, with zero decryption failures and no ICE restart. Any Redis permission
error in any unit log fails the test, including errors during cleanup. Separate wrong-ACL and wrong-unit runs must return the specific
expected-refusal code in systemd mode. The unit mutation hides the binary with
`InaccessiblePaths`, exercising hardening rather than replacing ExecStart. No failure is accepted merely because a test exited
nonzero. Fast boot-contract checks reject owner-only executable directories and
unsafe component ports. On systemd failure, the test prints each Relais unit's
status, journal and installed unit text, listening sockets, service identities,
and file ownership/modes. Exact generated secret values, credential assignments
and bearer tokens are redacted before printing or writing reports. Credential
environment-file contents are never dumped. The workflow uploads only the
redacted `relais-boot-diagnostics` artifact on failure; fake secret files and full
caller reports are never uploaded.

On macOS, run the same unit commands as plain processes:

```sh
python3.12 -m venv /your/scratch/venv
/your/scratch/venv/bin/pip install --require-hashes -r deploy/aws/tests/requirements.txt
/your/scratch/venv/bin/cfn-lint -r us-east-1 us-west-2 -t deploy/aws/preview.yaml
/your/scratch/venv/bin/python deploy/aws/tests/policy.py
/your/scratch/venv/bin/python deploy/aws/tests/sync-files.py
/your/scratch/venv/bin/python deploy/aws/tests/alarms-test.py
/your/scratch/venv/bin/python deploy/aws/tests/preflight-test.py
shellcheck deploy/aws/boot/*.sh deploy/aws/tests/*.sh
go build -tags noasm -o /your/scratch/bin/ ./cmd/relais-relay ./cmd/relais-worker ./cmd/relais-control ./cmd/relais-signal ./cmd/relais-load
/your/scratch/venv/bin/python -u deploy/aws/tests/boot-test.py \
  --bin /your/scratch/bin --work /your/scratch/new-trial-directory
```

The trial directory must not exist. It contains private fake credentials and
reports; keep it private and remove it after inspection. The harness stops only
its recorded children. Mac checks cannot show systemd credential delivery,
Linux hardening, pidfd behavior or namespace isolation. CI cannot establish AWS
provisioning, IAM enforcement, real ACM/DNS/ALB/WAF behavior, regional quotas,
EIP routing, managed failover durability, capacity, upgrade/rollback or cleanup.
Those require a separately approved, capped paid AWS acceptance run. No AWS
account was used to author or locally test this template.
