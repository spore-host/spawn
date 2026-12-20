## `spawn launch`

*Aliases: , run, create*

Launch an EC2 instance with smart defaults.

Three ways to use:
  1. Interactive wizard (default if no input)
  2. From truffle JSON via pipe
  3. Direct with flags

Examples:
  # Interactive wizard
  spawn launch

  # From truffle
  truffle find m7i.large | spawn launch

  # Direct
  spawn launch --instance-type m7i.large --region us-east-1

```
spawn launch <name> [flags]
```

**Flags:**

| Flag | Short | Type | Default | Description |
|------|-------|------|---------|-------------|
| `--active-ports` |  | string |  | TCP ports whose established connections are counted and reported (the spawn:logged-in-count tag). They do NOT prevent the idle stop: an abandoned browser tab holds a connection open forever. To keep a busy app alive, use --active-processes (e.g. '8787' for RStudio, '8787,8888' for RStudio+Jupyter) |
| `--active-processes` |  | string |  | Process names to monitor, prevents the idle stop while any are running (e.g. 'rsession' for RStudio, 'rsession,jupyter' for multiple) |
| `--allow-block-public-access` |  | bool |  | Launch even when spawn refuses because VPC Block Public Access blocks the instance's public IP: before anything is created spawn reads the region's BPA mode and exclusions, and refuses a launch with a public IP into the default VPC as AWS creates it when no exclusion opens it, since the instance would retire at boot (new Isengard and Merlon accounts are created with block-ingress). Anywhere else, and for --no-public-ip, spawn only warns, and this flag changes nothing. What BPA blocks is still printed. See https://github.com/spore-host/spawn/blob/main/docs/account-prerequisites.md#vpc-block-public-access |
| `--allow-cidr` |  | string |  | CIDR allowed to reach the managed Windows security group (RDP 3389 + SSH 22); default 0.0.0.0/0 |
| `--allow-cost-limit-overrun` |  | bool |  | Proceed even when the storage this launch creates exceeds --cost-limit on its own. You are committing to a bill the cap cannot bound. |
| `--allow-missing-endpoints` |  | bool |  | With --no-public-ip: launch even when the subnet lacks a VPC endpoint or NAT route it needs. What is missing is still listed; without it the bootstrap may not install spored, spored may not enforce --ttl or --cost-limit, and spawn connect may not reach the instance |
| `--ami` |  | string |  | AMI ID (ami-...); omit or use 'auto' to auto-detect the latest AL2023 |
| `--attach-volume` |  | stringArray |  | Attach an EBS volume from a snapshot, mounted at a path: snap-xxx:/mount/point[:ro]. Repeatable. Read-only is the common case for shared reference data. |
| `--auto-placement-group` |  | bool | `true` | Automatically create placement group for MPI job arrays (default: true) |
| `--az` |  | string |  | Availability zone. Pins the launch there; without it (and without --subnet-id), a single launch that hits a capacity error (InsufficientInstanceCapacity) tries the other zones that offer the instance type |
| `--batch-queue` |  | string |  | Batch job queue file (JSON) for sequential execution |
| `--bootstrap-egress` |  | string | `none` | With --no-public-ip: how the bootstrap reaches the few hosts outside AWS it fetches from (the EFA installer, and the AWS CLI on an image with none, such as stock Ubuntu) when the subnet has no NAT route. none (default): it does not, and such a launch is refused, naming what it needs. proxy: through a spawn egress proxy in the VPC, a t4g.micro in a public subnet that spawn finds or creates, which forwards only to spawn's own bootstrap hosts; members get its client security group, and their own groups must allow outbound tcp 3128 to it. Only spawn's own fetches use it (the EFA installer and the packages it installs, spawn's apt-get, the AWS CLI download); --command and --mpi-command never see it. The VPC needs a public subnet routed to an internet gateway. Also set by SPAWN_BOOTSTRAP_EGRESS, or once with spawn defaults set bootstrap-egress proxy. On a parameter sweep: the sweep finds or creates the proxy of each member's VPC before any member launches; a detached sweep does so at --detach, and the sweep orchestrator replaces a proxy that has gone before it launches a member (#1515) |
| `--budget` |  | float64 |  | Budget limit in dollars for parameter sweeps (0 = no limit) |
| `--capacity-block` |  | bool |  | The --reservation-id is a Capacity Block for ML (sets MarketType=capacity-block); mutually exclusive with --spot (#216) |
| `--command` |  | string |  | Command to run on all instances. Runs on the BARE instance as the login user, not root (use sudo) — Docker and fuse are NOT installed, unlike 'spawn task run'. Its exit code is recorded to /tmp/SPAWN_EXITCODE and signals completion, so --on-complete fires when the command exits, pass or fail. Background jobs it leaves running are not waited for: completion is the command's own exit, after at most a 10 s drain of the output they hold, and they are killed when the instance terminates; 'wait' for any you need (#1459). The instance can only reach spawn's own S3 buckets unless you pass --s3-read/--s3-write, --iam-policy or --iam-policy-file. RUNS UNDER 'set -e': the shell has errexit enabled before your script starts, and 'set -uo pipefail' does NOT clear it — so '... \| head -n N' (SIGPIPE, rc 141) and 'wait $pid' on a failed job will end the run at that line instead of reporting. Start your script with 'set +e' to take over error handling. The effective options are printed to /var/log/spawn-command.log at start (#707). |
| `--completion-delay` |  | string | `30s` | Grace period after completion signal |
| `--completion-file` |  | string | `/tmp/SPAWN_COMPLETE` | File to watch for completion signal |
| `--completion-webhook-url` |  | string |  | On workload completion (--completion-file detected), spored POSTs a fire-once, best-effort notice to this URL (spawn#497) — lets a caller wait on its own webhook/queue instead of polling an artifact against a pre-guessed deadline; empty = disabled |
| `--compliance-strict` |  | bool |  | Strict mode: fail on warnings (default: show warnings only) |
| `--config` |  | string |  | Launch config YAML file (supports plugins: list) |
| `--cost-limit` |  | float64 |  | Total spend ceiling in USD, covering compute AND storage (0 = disabled). spored terminates the instance when compute + EBS + public IPv4 reaches it, counting a Spot instance's compute at the Spot price it samples (or, if it cannot read that price, at the on-demand rate, and says so); a launch whose storage alone exceeds it is refused up front, because storage outlives the instance and spored cannot reclaim it against the cap. |
| `--count` |  | int | `1` | Number of instances to launch (job array) |
| `--detach` |  | bool |  | Run sweep orchestration in Lambda (the default for parameter sweeps; without --max-concurrent, min(rows, 10) at a time) |
| `--dns-api-endpoint` |  | string |  | Lambda Function URL of a custom DNS updater (https://&lt;id&gt;.lambda-url.&lt;region&gt;.on.aws/). Also SPAWN_DNS_API_ENDPOINT, dns.api_endpoint in ~/.spawn/config.yaml, or SSM /spawn/dns/api_endpoint |
| `--dns-domain` |  | string |  | Register DNS under this zone instead of spore.host (needs an updater serving it; see docs/custom-dns.md). Also SPAWN_DNS_DOMAIN, dns.domain in ~/.spawn/config.yaml, or SSM /spawn/dns/domain |
| `--dns-function-arn` |  | string |  | ARN of the Lambda function behind --dns-api-endpoint; the instance role is granted lambda:InvokeFunctionUrl on it (required with a custom endpoint). Also SPAWN_DNS_FUNCTION_ARN, dns.function_arn in ~/.spawn/config.yaml, or SSM /spawn/dns/function_arn |
| `--dns` |  | string |  | Override DNS name if different from --name (advanced) |
| `--dry-run` |  | bool |  | Resolve and print the launch configuration without launching anything (no AWS mutation) |
| `--efa-group` |  | string |  | With --efa: create or join the security group spawn-efa-NAME, which admits all traffic between its members, so separate launches (different instance types, no --mpi) can share one EFA fabric. Launch them in one AZ. Unused groups are deleted by the reaper |
| `--efa-interfaces` |  | int |  | With --efa: number of EFA interfaces, one per network card (0 = every EFA the instance type supports; 1 = a single interface). More than one gets its public IP from an Elastic IP, released on terminate |
| `--efa-secondary-type` |  | string | `efa-only` | With --efa on a multi-card type (more than one EFA interface): the interface type on each network card after card 0. efa-only (default) is the EFA device alone, with no IP, so all IP traffic uses card 0. efa is EFA with ENA: each card also gets a private IP in the launch subnet, so IP traffic (S3, say) can use that card's bandwidth. Only the primary interface gets the public or Elastic IP. The OS must route the extra interfaces: Ubuntu's cloud-init and Amazon Linux's amazon-ec2-net-utils set up per-interface policy routing at boot; spawn adds none. Refused without multi-card EFA |
| `--efa` |  | bool |  | Enable Elastic Fabric Adapter for ultra-low latency MPI (requires supported instance types) |
| `--efs-id` |  | string |  | EFS filesystem ID to mount (fs-xxx) |
| `--efs-mount-options` |  | string |  | Custom EFS mount options (overrides profile) |
| `--efs-mount-point` |  | string | `/efs` | EFS mount point (default: /efs) |
| `--efs-profile` |  | string | `general` | EFS performance profile: general, max-io, max-throughput, burst |
| `--egress-proxy-idle` |  | duration | `72h0m0s` | With --bootstrap-egress proxy: how long a proxy this launch creates may go with nothing proxied before it is retired. At most the proxy's life of 144h0m0s (the TTL reaper's ceiling less a day), which ends it regardless |
| `--estimate-only` |  | bool |  | Show cost estimate and exit without launching |
| `--fsx-create` |  | bool |  | Create new FSx Lustre filesystem with S3 backing (requires --fsx-lifecycle) |
| `--fsx-export-path` |  | string |  | S3 path to export to (e.g., s3://bucket/prefix) |
| `--fsx-id` |  | string |  | Existing FSx Lustre filesystem ID to mount (fs-xxx) |
| `--fsx-import-path` |  | string |  | S3 path to import from (e.g., s3://bucket/prefix) |
| `--fsx-lifecycle` |  | string |  | FSx lifetime (REQUIRED with --fsx-create): 'ephemeral' (reclaimed asynchronously once the instance is gone — by the out-of-band reaper, not by 'spawn terminate') or 'durable' (persists; requires --fsx-ttl) |
| `--fsx-mount-point` |  | string | `/fsx` | FSx mount point (default: /fsx) |
| `--fsx-recall` |  | string |  | Recall FSx filesystem by stack name (recreate from S3) |
| `--fsx-s3-bucket` |  | string |  | S3 bucket for FSx import/export (required with --fsx-create) |
| `--fsx-skip-validate` |  | bool |  | Skip FSx filesystem validation (for testing) |
| `--fsx-storage-capacity` |  | int32 | `1200` | FSx storage capacity in GB (1200, 2400, or increments of 2400) |
| `--fsx-throughput` |  | int32 | `125` | FSx PERSISTENT_2 throughput in MB/s/TiB (125, 250, 500, or 1000; default: 125) |
| `--fsx-ttl` |  | string |  | FSx time-to-live, required for --fsx-lifecycle=durable (e.g. 7d, 720h) — the filesystem is reaped this long after creation once no instance is using it |
| `--hibernate` |  | bool |  | Configure the instance for hibernation (encrypted root sized for RAM). Implied by --on-idle hibernate and --on-complete hibernate |
| `--iam-allow-full-access` |  | bool |  | Permit wildcard *:FullAccess --iam-policy templates (s3:*/dynamodb:*/sqs:* on all resources) on the instance role; off by default — prefer scoped ReadOnly/WriteOnly |
| `--iam-managed-policies` |  | stringSlice |  | AWS managed policy ARNs |
| `--iam-policy-file` |  | string |  | Custom IAM policy JSON file |
| `--iam-policy` |  | stringSlice |  | Service-level policies (e.g., s3:ReadOnly,dynamodb:WriteOnly). Wildcard *:FullAccess templates require --iam-allow-full-access |
| `--iam-role-tags` |  | stringSlice |  | Tags for IAM role (key=value format) |
| `--iam-role` |  | string |  | IAM role name (creates if doesn't exist, and writes this launch's policies onto it). spored-* and spawn-instance-* names are refused: those are spawn's own roles, shared by other launches (#1763) |
| `--iam-trust-services` |  | stringSlice | `[ec2]` | Services that can assume role |
| `--idle-cpu-threshold` |  | string |  | CPU percentage below which spored counts the instance as idle (above 0, at most 100; default 5). Stored in the launch's config object, not a tag |
| `--idle-timeout` |  | string |  | Stop the instance after this much idleness (see --on-idle), e.g. 30m, 2h, 1d (defaults to 1h if neither --ttl nor --idle-timeout set) |
| `--imds-hop-limit` |  | int |  | IMDSv2 PUT response hop limit (1-64; default 1). Set 2 when a container on Docker's bridge network must use the instance role. IMDSv2 is always required |
| `--instance-names` |  | string |  | Instance name template (e.g., 'worker-{index}', default: '{job-array-name}-{index}') |
| `--instance-profile` |  | string |  | Attach this EXISTING IAM instance profile by name, bypassing all --iam-role/--iam-policy/--iam-policy-file resolution and the spored-instance-profile default entirely. Use when you need a deterministic, auditable choice instead of spawn's create/reuse heuristic (#550) — e.g. a profile you've already scoped to a specific data bucket. A --nested-spawn role (spawn-instance-nested-*) named here requires --ttl, as --nested-spawn does. |
| `--instance-type` |  | string |  | Instance type |
| `--interactive` |  | bool |  | Force interactive wizard |
| `--job-array-name` |  | string |  | Job array group name (required if --count &gt; 1) |
| `--keep-on-error` |  | bool |  | If the launch fails after the instance was created (spored never came up, it never reached running, ...), keep the instance instead of terminating it. For a job array or sweep, keep every member when the launch fails part way, and keep a member whose spored never came up. A kept instance has no TTL/idle/cost-limit enforcement until spored is confirmed running |
| `--key-name` |  | string |  | SSH key pair name (EC2 KeyName) |
| `--launch-delay` |  | string | `0s` | Delay between instance launches (e.g., 5s) |
| `--max-concurrent-auto` |  | bool |  | Derive --max-concurrent from the account's real AWS quota headroom for the sweep's instance type(s)/region, instead of a user-supplied number (spawn#492) |
| `--max-concurrent-per-region` |  | int |  | Max instances running simultaneously per region (0 = unlimited) |
| `--max-concurrent` |  | int |  | Max instances running simultaneously. 0 (the default): a detached sweep runs min(rows, 10) at a time, a --no-detach sweep all at once |
| `--metrics-bind` |  | string |  | With --metrics: the address to listen on, an IP address or localhost (default localhost; 0.0.0.0 for a scraper on another host) |
| `--metrics-path` |  | string |  | With --metrics: the HTTP path to serve metrics on (default /metrics) |
| `--metrics-port` |  | int |  | With --metrics: the metrics server's port, 1024-65535 (default 9090) |
| `--metrics` |  | bool |  | Start spored's Prometheus metrics server and tag the instance spawn:metrics-enabled=true, which deployment/prometheus's EC2 discovery matches. It listens on localhost unless --metrics-bind is set, and the security group must admit the scraper (see docs/self-hosted-monitoring.md) |
| `--min-viable` |  | int | `1` | Job array: minimum members that must launch for success (default 1; ignored for --mpi) |
| `--mode` |  | string | `balanced` | Distribution mode: balanced (fair share) or opportunistic (prioritize available regions) |
| `--mpi-command` |  | string |  | Command to run via mpirun across the MPI cohort (alternative to --command). Rank 0 runs mpirun as root. Its output goes to /var/log/spawn-command.log on rank 0 (read it with 'spawn array logs &lt;name&gt; --index 0'), and its exit code is recorded to /tmp/SPAWN_EXITCODE there. When it exits, pass or fail, every member is signalled, so --on-complete fires across the whole cohort. Background jobs a rank leaves running are not waited for: a rank ends at its command's own exit, after at most a 10 s drain of the output they hold, and they are killed when the instance terminates; 'wait' for any you need (#1479). |
| `--mpi-processes-per-node` |  | int |  | MPI processes per node (default: vCPU count) |
| `--mpi` |  | bool |  | Enable MPI cluster setup (requires --count &gt; 1) |
| `--name` |  | string |  | Name your spore (sets Name tag, DNS, and hostname). Either this or the positional form 'spawn launch &lt;name&gt;'; both are accepted (#499). |
| `--nested-spawn` |  | bool |  | Give the instance an IAM role that lets a spawn CLI running on it launch, list, connect to, extend and terminate its own child instances (e.g. a workflow head node). Opt-in: the default spored-instance-role never gets these grants. Children are tagged spawn:managed=true and get their own TTL and spored; a nested spore cannot create IAM roles, so children use the default profile, an existing --instance-profile, or --nested-spawn. Requires --ttl. |
| `--nested-virtualization` |  | bool |  | Enable nested virtualization (run KVM/Hyper-V inside the instance). Requires a C8i/M8i/R8i instance type. |
| `--nist-800-171` |  | bool |  | Enable NIST 800-171 Rev 3 compliance mode |
| `--nist-800-53` |  | string |  | Enable NIST 800-53 compliance (low, moderate, high) |
| `--no-detach` |  | bool |  | Disable auto-detach for parameter sweeps (requires --ttl or --idle-timeout) |
| `--no-dns` |  | bool |  | Do not register DNS for this instance (by default spored registers the --name/--dns name). Overrides dns.enabled in ~/.spawn/config.yaml for this launch (#549) |
| `--no-public-ip` |  | bool |  | Launch with private IPs only: no public IP on any interface, and no Elastic IP for a multi-card --efa launch, so the region's Elastic IP quota does not limit the fleet. Needs --subnet-id, or --az to let spawn pick a subnet. Before anything is created spawn checks that the subnet can reach what spored and the SSM agent need: a 0.0.0.0/0 route to a NAT gateway or to a working NAT instance (running, source/destination check off, a public IPv4 address, in a subnet routed to an internet gateway), or VPC endpoints for s3 (gateway), ec2, ssm, ssmmessages and ec2messages (interface, private DNS enabled), and refuses the launch if not. On an image other than Amazon's Amazon Linux or a spawn create-ami image built from it (stock Ubuntu, say), which may have no aws CLI, the bootstrap also downloads it from awscli.amazonaws.com, so without a NAT route that launch needs --bootstrap-egress proxy. A sweep checks each member's subnet, a detached one at --detach. spawn connect uses SSM. Refused with --dns and --wait-for-ssh; the DNS record --name implies is skipped |
| `--no-timeout` |  | bool |  | Disable automatic timeout (NOT RECOMMENDED: creates zombie risk) |
| `--notify-platform` |  | string |  | Experimental, needs SPAWN_EXPERIMENTAL_CHAT=1: chat platform for lifecycle notifications: slack (default), teams, or discord |
| `--on-complete` |  | string |  | Action when workload signals completion: terminate, stop, hibernate. Use 'terminate' for batch/headless workloads — 'stop' leaves EBS (and any attached EIP) billing indefinitely, which is easy to forget in accounts without a hosted reaper |
| `--on-idle` |  | string |  | Action when the instance goes idle: stop (default) or hibernate. Mirrors --on-complete. NOTE: a stopped/hibernated instance keeps billing for its EBS volumes (and any attached Elastic IP) — for batch/headless work prefer --on-complete terminate so cost is fully bounded |
| `--os` |  | string |  | Target OS: windows or linux. Omit to auto-detect from the AMI. Use to force the OS for a custom AMI whose platform metadata is unset. |
| `--output-id` |  | string |  | Write sweep/instance ID to file for scripting |
| `--param-file` |  | string |  | Path to parameter sweep file (JSON/YAML/CSV). Not with --params |
| `--params` |  | string |  | Inline JSON sweep parameters, in the schema of a JSON param file (defaults, params and/or grid), e.g. '{"defaults":{"instance_type":"t4g.small"},"params":[{"lr":0.1},{"lr":0.01}]}'. Not a path: for a file, use --param-file. Not with --param-file |
| `--placement-group` |  | string |  | AWS Placement Group for MPI instances (auto-created if not specified) |
| `--plugin` |  | stringArray |  | Plugin to install at launch (ref[@version], repeatable) |
| `--pre-stop-timeout` |  | string |  | Max time to wait for --pre-stop command (default: 5m, spot: 90s; on spot never past the interruption) |
| `--pre-stop` |  | string |  | Shell command to run on the instance before any lifecycle-triggered stop/terminate (e.g., "aws s3 sync /results s3://bucket/") |
| `--print-config` |  | bool |  | Alias for --dry-run |
| `--queue-template` |  | string |  | Queue template name (use 'spawn queue template list' to see options) |
| `--quiet` |  | bool |  | Minimal output |
| `--region` |  | string |  | AWS region. Precedence: this flag &gt; SPORE_REGION/AWS_REGION &gt; your spore config &gt; auto-detect (auto-detect picks the lowest-latency region that actually offers the instance type) |
| `--regions-exclude` |  | stringSlice |  | Exclude these regions (supports wildcards: us-*, eu-*) |
| `--regions-geographic` |  | stringSlice |  | Geographic constraints: us, eu, ap, north-america, europe, asia-pacific |
| `--regions-include` |  | stringSlice |  | Only use these regions (supports wildcards: us-*, eu-*) |
| `--reservation-id` |  | string |  | Capacity Reservation / Capacity Block ID to launch into (fs-/cr-...) — instance must be in the reservation's AZ (#216) |
| `--s3-read` |  | stringArray |  | Grant the instance read access to this S3 bucket (repeatable). A launch instance can otherwise only reach spawn's own buckets, so a --command that reads your bucket gets a 403. Scoped to exactly the named buckets — unlike --iam-policy s3:ReadOnly, which grants read on every bucket in the account. |
| `--s3-write` |  | stringArray |  | Grant the instance write access to this S3 bucket (repeatable). Pair with --s3-read when the workload both reads inputs and writes results. |
| `--security-group-ids` |  | stringSlice |  | Security group IDs (comma-separated or repeated) |
| `--session-timeout` |  | string | `30m` | Auto-logout idle shells (0 to disable) |
| `--skip-mpi-install` |  | bool |  | Skip MPI installation (use with custom AMIs that have MPI pre-installed) |
| `--skip-region-check` |  | bool |  | Skip data locality region mismatch warnings |
| `--slack-workspace` |  | string |  | Experimental, needs SPAWN_EXPERIMENTAL_CHAT=1: Slack workspace ID for lifecycle notifications via spore-bot (e.g. T03NE3GTY) |
| `--spot-max-price` |  | string |  | Max Spot price |
| `--spot-webhook-url` |  | string |  | On spot interruption, spored POSTs a fire-once, best-effort notice to this URL within the ~2-min window (off-node consumers; empty = disabled) |
| `--spot` |  | bool |  | Launch as Spot instance. With a stop-based lifecycle (--idle-timeout, --on-complete stop\|hibernate, --hibernate) the request is persistent so EC2 can stop it; otherwise one-time |
| `--strata-formation` |  | string |  | Strata formation to activate (e.g. r-research@2024.03) |
| `--strata-profile` |  | string |  | Path to a Strata profile YAML file |
| `--strata-registry` |  | string | `s3://strata-registry` | Strata registry S3 URL |
| `--subnet-id` |  | string |  | Subnet ID |
| `--sweep-name` |  | string |  | Human-readable sweep identifier (auto-generated if empty) |
| `--tag` |  | stringArray |  | Custom tag key=value on the instance and its created volumes (repeatable). The spawn: prefix is reserved. |
| `--team` |  | string |  | Team ID: tag instance with spawn:team-id for team-shared access |
| `--template-var` |  | stringToString |  | Template variables (key=value) |
| `--tracing-exporter` |  | string |  | With --tracing: where spans go. Only stdout (the default) is available; xray is refused, because the instance role spawn creates does not grant xray:PutTraceSegments |
| `--tracing-sampling` |  | string |  | With --tracing: the fraction of traces kept, 0 to 1 (default 0.1) |
| `--tracing` |  | bool |  | Turn on spored's OpenTelemetry tracing. Spans go to spored's journal (the stdout exporter) |
| `--ttl` |  | string |  | Auto-terminate after duration (e.g., 8h, 90m, 1d, 2d12h; defaults to 1h idle if not set) |
| `--user-data-file` |  | string |  | User data file |
| `--user-data` |  | string |  | User data (@file or inline) |
| `--volume-size` |  | int32 |  | Root EBS volume size in GiB (0 = use AMI default) |
| `--vpc` |  | string |  | VPC ID |
| `--wait-for-running` |  | bool | `true` | Wait until running |
| `--wait-for-ssh` |  | bool |  | Linux: also wait (up to 2 min) for SSH on port 22; refused at once if no attached security group allows tcp/22. Off by default: spawn connect uses SSM, and spored is verified either way. --wait-for-ssh=false, given explicitly, skips the spored check too (Windows: skips the password wait) |
| `--wait-timeout` |  | string |  | Timeout for --wait (e.g., 2h, 30m, 0=no timeout) |
| `--wait` |  | bool |  | Wait for a detached parameter sweep to complete (not with --no-detach) |
| `--webhook-correlation` |  | string |  | Opaque blob echoed verbatim in the spot-webhook/completion-webhook payload so a consumer can correlate the event to its own record (never parsed by spawn) |
| `--webhook-timeout` |  | string |  | Hard cap on the spot-webhook/completion-webhook POST so it can't eat the reclamation window or delay the completion action (default: 2s) |
| `--yes` | `-y` | bool |  | Skip confirmation prompts: the launch summary and maximum-cost question on an interactive terminal, the cross-region data-locality warning, and launching without a TTL. Non-interactive runs never ask, but always print the maximum cost |

