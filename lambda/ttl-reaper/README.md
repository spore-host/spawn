# spawn TTL reaper

Out-of-band backstop that terminates spawn-managed EC2 instances past their
deadline — even when the in-instance `spored` daemon is dead.

## Why

Instance lifetime is normally enforced from *inside* the instance by `spored`'s
monitor loop (TTL / idle / cost / on-complete / pre-stop). [#65] showed that
when that loop silently dies, all of it stops — and instances run forever. The
reaper enforces the same deadline from the outside, so a spore can never outlive
its deadline regardless of `spored`'s health.

It is a **backstop, not a replacement**: `spored` remains the primary, graceful
enforcer (it runs the pre-stop hook, deregisters DNS, stops vs terminates per
policy). The reaper only catches what `spored` missed.

A reaper-kill is an external `TerminateInstances`. By default it does **not** run
the in-instance pre-stop hook; with `REAPER_GRACEFUL=true` ([#187]) it first
attempts the hook over SSM, bounded by `REAPER_GRACEFUL_MAX_WAIT`, and terminates
regardless of the outcome. That attempt runs the hook as the instance's
`spawn:local-username` and is **skipped entirely** if that tag is missing or does
not name a valid non-`root` user — SSM commands run as root, and both the hook and
the username are instance-writable tags, so running one without dropping privilege
would be arbitrary root execution on any spawn-managed instance in the account
(GHSA-8q3p-qcv8-2pr4). Skipping cannot weaken the deadline guarantee: termination
happens either way.

A running `spawn task run` instance (tagged `spawn:task-id`) is different: before
terminating it, the reaper always runs the task's terminal-flush hook over SSM
([#1186]), the same command `spawn terminate` sends, so the task's `command.log`
and `completion.json` reach its results prefix. It is bounded at 60 s, runs only
spawn's own root-owned `/etc/spawn/task-flush.sh` after the same trust check
spored applies (nothing from a tag is interpolated), and the terminate follows
whatever happens.

## What it does

Every schedule tick (`rate(10 minutes)` by default) it scans the configured
regions for instances tagged `spawn:managed=true` (running **and** stopped — an
idle-stopped instance runs no daemon, so only the reaper will ever reclaim it,
[#71]) and terminates any where **either**:

1. `now > spawn:ttl-deadline` (the authoritative, launch-anchored deadline) —
   or, when that tag is missing or unparseable, `now > spawn:launch-time +
   spawn:ttl`, the deadline spored itself enforces in that case ([#990]), or
2. `now - spawn:launch-time > REAPER_MAX_AGE` — a hard ceiling that fires even
   for `--no-timeout` / missing / unparseable deadlines.

For (1) there is one grace ([#1186]): a **running** instance whose
`spawn:last-heartbeat` is fresh (spored checked in within 10 minutes) is left up
to `REAPER_TTL_GRACE` (default 10m) past its deadline, because spored is alive to
enforce that deadline itself and flushes the task record on the way out. A stale
or missing heartbeat, or a stopped instance, is reaped at the deadline.

Note that (2) is a genuine **ceiling**, not a fallback: it applies to an instance
whose deadline is still in the future. A within-deadline instance older than
`REAPER_MAX_AGE` is reaped, because `spawn:ttl-deadline` is writable from inside
the instance and an honored far-future deadline would make a spore permanently
unreapable ([#76]). Within-deadline instances under the ceiling are spared — the
deadline is honored intent, up to the ceiling.

It also (when configured) tears down a reaped instance's Route53 records ([#247])
and — with `REAPER_DNS_SWEEP=true` — runs a **DNS reconciliation sweep** ([#438]):
per account, it lists the `{base36}.{domain}` A-records and deletes any whose IP
has no live (`running`/`pending`) `spawn:managed` instance. This catches records
orphaned when an instance exits abruptly (hard crash, out-of-band terminate, fast
spot reclaim) and has since aged out of the EC2 API — the instance-driven #247
teardown can't see those. The sweep aborts without deleting anything if a region's
live-instance scan errors (never delete against a partial live set), and honors
`REAPER_DRY_RUN`.

The sweep also reports **unmanaged subdomains** ([#457]) — records under accounts
absent from `REAPER_ROLE_ARNS`, which the per-account sweep cannot see at all — and
annotates each with the portal registry's lifecycle verdict. With
`REAPER_DNS_EXPIRE=true` it can delete the ones the registry has proven dormant or
offboarded ([#466]). See [DNS expiry](#dns-expiry-466).

Every run classifies its own failures and alarms when it could not look at all
([#469]) — see [Failure observability](#failure-observability-469). A reaper that
silently reaches nothing is indistinguishable from a fleet with nothing expired, and
that was the state before #469.

## Multi-account coverage

A spore lands in **whatever account the caller's credentials point at** — spawn
has no fixed launch account. So the reaper must cover **every** account that
launches spores, not just one. It does this by assuming one cross-account role
per account (`REAPER_ROLE_ARNS`), and optionally scanning its own account
(`REAPER_SCAN_SELF`). Add a new account by deploying the cross-account role
there and appending its ARN to the list.

## Terminated-instance events ([#1287])

In a **nondefault VPC**, EC2 refuses to release an associated Elastic IP
(`InvalidIPAddress.InUse`). On a multi-interface EFA instance the launch Elastic
IP is the instance's only egress, so spored cannot disassociate and then release
it: it is left to the reaper. Without events that means the next sweep after a
15-minute grace, holding a slot of the region's Elastic IP quota (5 by default)
while a fan-out relaunches.

With events, EC2's own `EC2 Instance State-change Notification` (state
`terminated`) invokes the reaper for that one instance, which asks EC2 to confirm
the termination and releases the instance's launch Elastic IPs through the same
`pkg/elasticip` release and tag checks as everything else, with no grace. It
retries an address EC2 still reports in use a few times, then leaves it to the
sweep. An event never runs the full scan. The release follows
`REAPER_ELASTIC_IPS` and `REAPER_DRY_RUN` exactly as the sweep does (`report`
logs `WOULD release Elastic IP ...`). An event from an account or region the
reaper is not configured for is ignored.

| Deploy path | What carries the events | Regions |
|---|---|---|
| `spawn reaper deploy` (self-hosted) | a rule on the account's default bus, `spawn-ttl-reaper-selfscan-instance-terminated`, targeting the function | the deploy region only; others wait for the sweep |
| operated reaper (`make deploy INSTANCE_EVENTS=on`) | member rule `spawn-ttl-reaper-instance-terminated` in each launch region → the reaper account's bus `spawn-ttl-reaper-<env>-instance-events` → rule → function | every region in `MEMBER_REGIONS` (default: the reaper's `Regions`) |

The operated reaper's bus admits `events:PutEvents` only from the forwarder role
of each account in `RoleArns` (that ARN with `-events` appended), so it admits
exactly the accounts the reaper already assumes into. No wildcard and no
organization principal. Order matters, because the bus policy names the
forwarder roles:

```bash
# 1. In each member account: the role stack with InstanceEvents=on, which
#    creates the forwarder role spawn-ttl-reaper-ec2-events (off by default)
aws cloudformation deploy --region us-east-1 --stack-name spawn-ttl-reaper-ec2 \
  --template-file ../../deployment/cloudformation/ttl-reaper-cross-account-role.yaml \
  --capabilities CAPABILITY_NAMED_IAM --parameter-overrides InstanceEvents=on
# 2. In each member account: the rule, in every launch region
make member-events-deploy            # MEMBER_REGIONS=... to override
# 3. In the infra account: create the bus, its policy and rule
make deploy INSTANCE_EVENTS=on
```

`InstanceEvents` defaults to `off`, and a `make deploy` that does not name it
keeps the deployed value. To remove it all: `make deploy INSTANCE_EVENTS=off`
(or delete the stack), then `make member-events-teardown` in each member account,
then redeploy its `spawn-ttl-reaper-ec2` stack with `--parameter-overrides
InstanceEvents=off`, which deletes the forwarder role (an account that never
turned it on never had one). `aws cloudformation deploy` keeps a parameter it is
not given, so a later redeploy of the role stack leaves the setting as it is. `spawn reaper
teardown` removes the self-hosted rule. `spawn footprint` lists the buses and
the rules on them.

## Configuration (env vars)

| Var | Default | Meaning |
|-----|---------|---------|
| `REAPER_ROLE_ARNS` | dev role | Comma-separated cross-account role ARNs — **one per spore-launching account** |
| `REAPER_SCAN_SELF` | `false` | Also scan the Lambda's own account directly (no assume-role) |
| `EC2_ROLE_ARN` | (unset) | Back-compat: a single role ARN, folded into the list |
| `EC2_EXTERNAL_ID` | `spawn-ttl-reaper` | ExternalId for the assume-role |
| `REAPER_REGIONS` | 11 release-bucket regions | Comma-separated regions to scan |
| `REAPER_MAX_AGE` | `168h` (7d) | Hard max-age ceiling (Go duration, or days: `7d`) |
| `REAPER_TTL_GRACE` | `10m` | How long past its TTL deadline a running instance with a fresh `spawn:last-heartbeat` is left for spored to end itself ([#1186]). `0` to `1h`; `0` reaps at the deadline. Template parameter `TtlGrace` (default `''`, i.e. `10m`) / make variable `TTL_GRACE` / `spawn reaper deploy --ttl-grace`; a deploy that does not name it keeps the deployed value. The heartbeat is instance-writable, which is why the grace is capped; `REAPER_MAX_AGE` still applies |
| `REAPER_DRY_RUN` | `true` | When true, log `WOULD reap` + notify without terminating |
| `REAPER_NOTIFY_URL` | (empty) | Slack-incoming-webhook URL; every reap is posted here |
| `REAPER_DNS_ZONE_ID` | (empty) | Route53 hosted zone ID; with `REAPER_DNS_DOMAIN`, the reaper deletes a reaped instance's DNS records (#247) |
| `REAPER_DNS_DOMAIN` | (empty) | Domain for the zone above (e.g. `spore.host`); both empty = DNS teardown disabled |
| `REAPER_DNS_EXTRA_ZONE_IDS` | (empty) | Comma-separated further hosted zone IDs to cover (#1065): custom zones spores register in with `--dns-domain` (#891). Each zone's domain is read from Route53 at startup. Teardown deletes in the zone the instance's `spawn:dns-domain` names (else the primary); the sweep, the unmanaged-subdomain report and lease expiry walk every zone. Needs the two above. Template parameter `DnsExtraZoneIds` / make variable `DNS_EXTRA_ZONE_IDS` |
| `REAPER_DNS_SWEEP` | `false` | With a zone configured, also run a **DNS reconciliation sweep** (#438): delete `{base36}.{domain}` A-records whose IP has no live instance — catches records orphaned by abrupt exits the #247 teardown can't. Honors `REAPER_DRY_RUN`. Also emits the **unmanaged-subdomain** report (#457) |
| `REAPER_DNS_EXPIRE` | `false` | With the sweep on, **delete** the A-records under an unmanaged subdomain whose account the portal registry has proven `dormant` or `offboarded` ([#466]). Requires `REAPER_DNS_SWEEP` (the walk runs inside the sweep) and honors `REAPER_DRY_RUN`. Read the report before enabling — see [DNS expiry](#dns-expiry-466) |
| `REAPER_DNS_LEASE_EXPIRE` | `false` | With the sweep on, **delete** an A-record under an account subdomain this reaper does **not** cover when its owner has stopped renewing its DNS lease for longer than `pkg/dns.LeaseMaxAge` (6h), plus the lease itself, and any lease whose A-record is already gone. The only backstop for a record left by an abruptly terminated instance in an account the reaper holds no credentials in. Records with no lease (every spored before leases) and records in covered accounts are never touched. Requires `REAPER_DNS_SWEEP`, honors `REAPER_DRY_RUN`. See [DNS leases](#dns-leases) |
| `REAPER_NET_RESOURCES` | `report` | Reclaim spawn-managed **security groups** and **cluster placement groups** with no instance referencing them, older than **7 days** ([#685]); a per-instance Windows group (`spawn-windows-<name>`, `spawn:purpose=windows`) after **1 hour**, since nothing reuses it ([#1623]); and the EC2 **key pairs** a nested-spawn head imported for one session (`spawn:purpose=ssh-key-session`) that no instance uses, after **1 hour** ([#1621]; the rule is `pkg/keypairsweep`, shared with `spawn cleanup --session-keys`). A user's workstation key (`spawn:purpose=ssh-key`) is never selected, and the role's `ec2:DeleteKeyPair` grant is conditioned on the session purpose, so it cannot be deleted. `report` logs what it *would* reclaim and deletes nothing; `reap` deletes; `off` skips the sweep entirely. Launch Elastic IPs are **not** governed by this; see `REAPER_ELASTIC_IPS`. Three values and **not** folded into `REAPER_DRY_RUN` on purpose — production runs with the dry run off, so a boolean would arm a new destructive sweep on upgrade and the only preview would be disarming the live instance reaper. A typo resolves to `report`; `REAPER_DRY_RUN` always wins |
| `REAPER_ELASTIC_IPS` | unset: `reap`, or `off` when `REAPER_NET_RESOURCES=off` | The orphaned launch **Elastic IP** sweep ([#661], [#1232]), independent of `REAPER_NET_RESOURCES`. Template parameter `ElasticIps` (default `''`, i.e. unset) / make variable `ELASTIC_IPS` / `spawn reaper deploy --elastic-ips`. Unset keeps the behaviour from before the variable existed, so a redeploy that does not name it changes nothing. Selects addresses tagged `spawn:managed=true`, `spawn:purpose=efa-public-ip` and `spawn:instance-id` (a multi-interface EFA launch allocates one), and releases one only when **all** hold: it is unassociated; its instance is terminated or absent from `DescribeInstances`; and its `spawn:created` stamp is at least **15 minutes** old, or `DescribeInstances` lists its instance as `terminated` ([#1287]: the grace exists for an instance not yet visible, which a terminated one is not). EC2 reports no allocation time for an address; one without a usable stamp is stamped `spawn:reaper-first-seen` on first sight and aged from that. Such an address bills by the hour and counts against the per-region Elastic IP quota, and a Spot reclaim leaves one behind every time. `reap` releases them, and also releases the address of an instance the reaper has just terminated; `report` logs `WOULD release Elastic IP <alloc> (<ip>) ...` for exactly the addresses `reap` would release and changes nothing; `off` skips both. Counted in the run summary as `elastic_ips_scanned`, `elastic_ips_released`, `elastic_ips_would_release` and `elastic_ips_skipped`. A typo resolves to `report`; `REAPER_DRY_RUN` always wins |
| `REAPER_INSTANCE_ROLES` | `report` | The per-task **IAM role** sweep ([#1300]). `pkg/aws.CreateOrGetInstanceProfile` names a task's role and instance profile `spawn-instance-<hash of its policy>`, one pair per distinct set of buckets, and nothing else deletes them, so a fan-out walks an account towards the IAM role quota (1,000 by default). Template parameter `InstanceRoles` (default `report`) / make variable `INSTANCE_ROLES` / `spawn reaper deploy --instance-roles`; a deploy that does not name it keeps the deployed value. Runs once per account per run (IAM is global) and deletes a role and its profile only when **all** hold: both are tagged `spawn:managed=true`; neither's `spore-host:managed-by` names another tool (spawn's library tagged what it made for calque and lagotto `spawn:managed=true` too, [#1800]); the role is in no other profile; no instance in **any region enabled in the account** (`ec2:DescribeRegions` with `AllRegions=false`, plus `REAPER_REGIONS`), pending through stopped (shutting-down included), has the profile attached; the role and its profile are at least **24 hours** old (a young profile is a launch recreating it); and IAM's `RoleLastUsed` is at least 24 hours ago (or absent). If the region list or any region cannot be read, nothing in that account is touched that run. A role an **enabled schedule** names is kept ([#1378]): the function reads the `spawn-schedules` table (us-east-1) and each params object (`spawn-schedules-*/schedules/*`) in its own account, on its own credentials, and keeps every profile in an active, not-run-out schedule's `defaults.iam_role` or a row's `iam_role` (logged `role <name> kept: referenced by schedule <id>`, counted in `instance_roles_referenced`); a paused, cancelled, deleted or run-out schedule protects nothing. A role whose profile carries a `spawn:last-launch` stamp under 24 hours old is kept too, and counted in `instance_roles_skipped`: each launch that creates or reuses the profile writes it, and `spawn schedule create` and `spawn schedule resume` write it on each `spawn-instance-*` profile their params name before they write the schedule's record ([#1802]). The function reads the profile again for each role, after the table, so a schedule created in between keeps its role. If the schedules cannot be read completely (AccessDenied, throttling, a failed page, an enabled schedule's missing params object), no role is deleted that run and the account is counted in `instance_roles_references_unreadable` (and in `errors` unless AccessDenied). A `spawn-schedules` table that does not exist is not that ([#1795]): it holds no schedule, so the sweep runs, logs `instance-roles: <account>: read schedules (...): the table does not exist, so no schedule names a role` once per account, and counts nothing. Only DynamoDB's `ResourceNotFoundException` on the scan's first page means that; on a later page it is a failed page. Delete order: remove the role from the profile, delete its inline policies, detach its managed policies, delete the profile, delete the role. `spored-instance-role` (the shared default) is never touched, and the IAM grants (pkg/reaperiam, both templates) allow the deletes only on `spawn-instance-*` names tagged `spawn:managed=true`. `report` logs `WOULD delete role <name> ...` for exactly the roles `reap` would delete and changes nothing; it is the default because this is new deletion behaviour. `reap` deletes and logs `DELETED role <name> ...`; `off` skips it. Counted as `instance_roles_scanned`, `instance_roles_deleted`, `instance_roles_would_delete` and `instance_roles_skipped`; an account whose member role predates the grant is counted in `instance_roles_accounts_denied` until `ttl-reaper-cross-account-role.yaml` is redeployed there. `spawn cleanup --instance-roles` applies the same rule (`pkg/instancerole`) from a workstation. A typo resolves to `report`; `REAPER_DRY_RUN` always wins |
| `REAPER_POOL_QUEUES` | `report` | The abandoned-pool sweep ([#1351]). `spawn pool create` makes an SQS queue `spawn-pool-<run id>` and `spawn pool submit` stages each task's spec under `staging/pool-specs/<run id>/` in `spawn-results-<account>-<region>`; only `spawn pool drain` removed the queue, and nothing removed the specs. Template parameter `PoolQueues` (default `report`) / make variable `POOL_QUEUES` / `spawn reaper deploy --pool-queues`; a deploy that does not name it keeps the deployed value. Once per account per run, after the regional scans, it checks **every region enabled in the account** (`ec2:DescribeRegions`, plus `REAPER_REGIONS`) for live instances (pending through stopped) holding a pool's worker profile (`spawn-instance-pool-<hash>`, or the pre-v0.147.0 `spawn-pool-worker-<hash>`) or its `spawn:pool-run-id` tag, then in each of `REAPER_REGIONS` deletes a queue only when **all** hold: it is tagged `spawn:managed=true` with a `spawn:pool-run-id` tag matching its name; no instance belongs to its pool; `ApproximateNumberOfMessages` and `ApproximateNumberOfMessagesNotVisible` are 0 (and `...Delayed`, when reported); and its `CreatedTimestamp` is at least **24 hours** ago. A run's staged specs are deleted (`DeleteObjects`, the account as `ExpectedBucketOwner`) once its queue is gone, no instance belongs to the pool, and the newest spec is 24 hours old; no other object is touched. Queues made before v0.147.0 are untagged and are kept (`spawn pool drain --run-id <id>` deletes one), and so are their specs. If the region list or any region cannot be read, nothing in that account is touched that run. The grants (pkg/reaperiam, both templates) are `sqs:ListQueues` on `*`, `sqs:GetQueueAttributes`/`ListQueueTags`/`DeleteQueue` on `spawn-pool-*`, and `s3:DeleteObject` on `spawn-results-*/staging/pool-specs/*` only. `report` logs `WOULD delete pool queue <name> ...` and `WOULD delete <n> staged pool spec(s) ...` for exactly what `reap` would delete and changes nothing; `reap` deletes (`DELETED pool queue ...`); `off` skips it. Counted as `pool_queues_scanned`, `pool_queues_deleted`, `pool_queues_would_delete`, `pool_queues_skipped`, `pool_specs_deleted`, `pool_specs_would_delete` and `pool_specs_failed`; an account whose member role predates the grant is counted in `pool_queues_accounts_denied` until `ttl-reaper-cross-account-role.yaml` is redeployed there. `spawn cleanup --pool-queues` applies the same rule (`pkg/poolqueue`) from a workstation. A typo resolves to `report`; `REAPER_DRY_RUN` always wins |
| `REAPER_SCHEDULE_PARAMS` | `report` | The orphaned schedule params sweep ([#1398]). Since #1382 a schedule's params (`spawn-schedules-<region>/schedules/<id>/params.yaml`) have no expiry; `spawn schedule cancel` and scheduler-handler delete them, but a one-time schedule whose only firing failed, or an `--end-after` schedule that is paused past its end or fires less often than every 30 days, leaves them behind once the record's TTL deletes the record. Template parameter `ScheduleParams` (default `report`) / make variable `SCHEDULE_PARAMS` / `spawn reaper deploy --schedule-params`; a deploy that does not name it keeps the deployed value. Once per run, on the function's **own** credentials (the schedules are in the reaper's account, as for #1378; the member role is unchanged), it lists the account's `spawn-schedules-*` buckets and deletes `schedules/<id>/params.yaml` only when **all** hold: the bucket is `spawn-schedules-<region>` or `spawn-schedules-<account>-<region>`; no record in the `spawn-schedules` table (us-east-1, scanned in full with a consistent read after the listing) has that `schedule_id` or names that key; the object is at least **30 days** old (`RecordTTLMargin`: the CLI uploads params before it writes the record); and its tags say it is a schedule's params, not a batch queue config (`Component=scheduler`, `ScheduleID=<id>`, no `QueueID`, and `<id>` of the form `sched-YYYYMMDD-HHMMSS`, which a pre-v0.148.0 queue config, tagged like params but named `queue-...`, is not). Unreadable tags keep the object. If the buckets cannot be listed or the table cannot be read completely nothing is deleted and the run counts in `schedule_params_unreadable`. With no params object to decide (no `spawn-schedules-*` bucket, or only empty ones) the table is not read at all, and a table that does not exist holds no record, so each object is decided on its age and tags alone and the run logs `schedule-params: the schedules table spawn-schedules does not exist in us-east-1, ...` once ([#1795]). The grants (pkg/reaperiam `ScheduleParamsSweepStatements`, the SAM template) are `s3:ListAllMyBuckets` on `*`, `s3:ListBucket` on `spawn-schedules-*` conditioned on `s3:prefix` `schedules/*`, and `s3:GetObjectTagging`/`s3:DeleteObject` on `spawn-schedules-*/schedules/*` only. `report` logs `WOULD delete schedule params s3://...` for exactly what `reap` would delete; `reap` deletes (`DELETED schedule params ...`); `off` skips it. Counted as `schedule_params_scanned`, `_deleted`, `_would_delete`, `_skipped` and `_failed`. `spawn cleanup --schedule-params` applies the same rule (`pkg/schedulesweep`). A typo resolves to `report`; `REAPER_DRY_RUN` always wins |
| `REAPER_LAUNCH_CONFIGS` | `report` | The launch config object sweep ([#1359]), the named deleter of the objects a launch stores at `launch-config/config-<sha256>.json` in `spawn-staging-<account>-<region>` and names in the instance's `spawn:config` tag (the spored settings fixed at launch: notifications, webhooks, active ports/processes, web app, idle CPU, metrics and tracing details). Template parameter `LaunchConfigs` (default `report`) / make variable `LAUNCH_CONFIGS` / `spawn reaper deploy --launch-configs`; a deploy that does not name it keeps the deployed value. In each of `REAPER_REGIONS`, per member account, after the instance reaps, it reads which instances (pending through stopped) and Spot requests (open, active, disabled: a persistent request's replacement reads its original's notification settings from the object, #1080) carry a `spawn:config`, then deletes an object only when **all** hold: its key is exactly `launch-config/config-<64 hex>.json`; nothing in the region names its sha; and it was last written over **24 hours** ago, checked again for that key just before the delete (a launch with the same settings re-uploads the same content-addressed key). If the instances or Spot requests cannot be read, nothing in that region is deleted. The grants (pkg/reaperiam, both templates) are `s3:ListBucket` on `spawn-staging-*` conditioned on `s3:prefix` `launch-config/*` (the task bootstrap objects beside them stay unlistable, #1274) and `s3:DeleteObject` on `spawn-staging-*/launch-config/config-*.json`; no object is read. The staging bucket's 30-day lifecycle rule (`spawn-staging-expire-backstop`) is the backstop for a region the reaper does not scan. `report` logs `WOULD delete launch config object s3://...`; `reap` deletes (`DELETED launch config object ...`); `off` skips it. Counted as `launch_configs_scanned`, `_deleted`, `_would_delete` and `_failed`; an account whose member role predates the grant is counted in `launch_configs_accounts_denied` until `ttl-reaper-cross-account-role.yaml` is redeployed there. A typo resolves to `report`; `REAPER_DRY_RUN` always wins |
| `REAPER_EMPTY_BUCKETS` | `report` | The empty-bucket sweep ([#1301]). Template parameter `EmptyBuckets` / make variable `EMPTY_BUCKETS` / `spawn reaper deploy --empty-buckets`; a deploy that does not name it keeps the deployed value. In each account and region it looks at exactly `spawn-staging-<account>-<region>` and `spawn-results-<account>-<region>` and deletes one only when **all** hold: it is tagged `spawn:managed=true` (or is an untagged results bucket on that exact name); every call names the account as `ExpectedBucketOwner`; it holds nothing (no object, version, delete marker or multipart upload in progress); it has no `spawn:fsx-stack-name` tag and, for a results bucket, no lifecycle rules (a re-created bucket would not get them back); and it has been empty for **7 days**. The staging bucket is never listed (no role spawn makes may list it, #1274): its emptiness is S3's own check, since `DeleteBucket` refuses a bucket holding anything, and its objects all expire after a day. S3 records no "empty since", so the sweep tags a bucket `spawn:empty-since` (RFC 3339) the first time it finds it empty and removes the tag when it finds it in use; a launch that uses the bucket removes it too. **No object is ever deleted**, and spawn re-creates either bucket on next use. `report` logs `WOULD delete <bucket>` and `WOULD stamp` and writes nothing, not even the tag, so the 7 days start when `reap` is armed; `reap` stamps and deletes (`DELETED <bucket>`); `off` skips it. Needs the S3 grants on `arn:aws:s3:::spawn-staging-*` (tagging and `DeleteBucket` only) and `arn:aws:s3:::spawn-results-*` in the member role and the ScanSelf policy; a role that predates them is logged with what to redeploy and counted in `empty_buckets_failed`. Counted as `empty_buckets_scanned`, `empty_buckets_stamped`, `empty_buckets_deleted`, `empty_buckets_would_delete` and `empty_buckets_failed`. A typo resolves to `report`; `REAPER_DRY_RUN` always wins |
| `REAPER_ACCOUNT_IDLE` | `report` | The account-idle sweep ([#1654], leave-no-trace spore-host/spore-host#752). **`report` (the default) never deletes**; `reap` ([#1657]) deletes spawn's footprint in a scope idle past the grace (**Reap**, below); `off` skips the sweep, calque's part with it. Once per account per run, after the other sweeps, it judges each of `REAPER_REGIONS` and the `global` (IAM) scope active or idle from every activity signal (a self-hosted reaper that may remove itself, `REAPER_SELF_REMOVAL`, also judges each other enabled region where spawn's lifecycle item is marked, [#1830]): spawn instances pending through stopped (`spawn:managed=true`), egress proxy instances (`spawn:egress-proxy`), spawn FSx being created or changed or younger than 30 min, `spawn-pool-*` queues in use (pkg/poolqueue's rule), calque's footprint (`pkg/calquefootprint`, every enabled region, read only when spawn's own signals are idle), and, from the reaper's own (infra) account, sweeps and pipelines not finished and schedules that will still fire for that account (`spawn-sweep-orchestration`, `spawn-pipeline-orchestration`, `spawn-schedules`). The global scope also counts a spawn instance in any enabled region. **A read that fails counts as active.** The verdict is recorded in the member account's `spore-host-lifecycle` table (`libs/lifecycle` `Observe`), and the scope is then judged by the lease's timed rules, as lagotto and spawn-ts judge ([#1705], `pkg/leasejudge`): a spawn creator's mark within the last hour, a hold (calque's) or a live lease keeps it in use (counted `_active`, logged `active: in use by the lease: ...`), and it is idle from the last activity its item records, or from the idleSince stored in it if that is later (a spawn v0.172.0 or older records no time when it marks). Once a scope has been idle for `REAPER_ACCOUNT_IDLE_GRACE` the sweep claims the teardown lease on the item exactly as it judged it (`ClaimIfUnchanged`: a launch that marked since wins), re-reads every signal (activity → `Release`), plans with `spawn footprint`'s own scan and rules (`pkg/aws` `AccountFootprint`, `pkg/footprintspawn`), in report mode runs the plan through `footprint.Execute` in report mode with the real lease and a deleter that cannot delete (`pkg/teardown.NewReportOnly`), logs every row (`account-idle REPORT account=<id> region=<scope> outcome=<would-delete\|kept\|refused\|skipped\|failed> type=... name=... arn=... reason=...`: `kept` is left for good, `refused` left for now, in use or in a bucket's grace) and a summary `account-idle REPORT account=<id> region=<scope> would_delete=N kept=M`, where `kept=M` is every row that is not would-delete, refused, skipped and failed included (reap counts them apart), logs calque's verdicts for the global scope when calque has no lease item of its own (`account-idle REPORT tool=calque ...`; `REAPER_CALQUE_IDLE`), then `Release`s; report mode never calls `Finish`. A release restarts the grace, so an account that stays idle is reported once per grace period. In report mode its only writes are to the lease: the observation, the claim, a heartbeat before each would-delete, the release, and removing a closing sentinel a dead teardown left in the table. **Reap** (`reap`, [#1657]): the same claim, re-check and plan, run through `footprint.Execute` in reap mode with `pkg/teardown.NewAccountIdle`: the deleter `spawn teardown` uses, except that it deletes no volume and terminates no instance. A detached spawn volume may hold your data, so it is logged `kept` (`the reaper never deletes a volume: a detached volume may hold your data; delete it by hand, or with spawn teardown`) and does not keep the lease from finishing; an instance is refused (the TTL sweeps end instances, and a running one makes the scope active anyway). In the plan's order (what depends on a resource first; each region before `global`), each row is re-read and judged again (`footprint.Deletable`: spawn's tags and name patterns, not `spore-host:role=service`, not `spore-host:permanent=true`, not user data, not a CloudFormation stack's, not in use), the lease is heartbeated (`Lease.Step`: a creator that took the lease stops the reap), and the row is deleted; `pkg/teardown` reads the instances again right before it deletes an instance profile, a role or a pool queue ([#1743]), and refuses one a live instance holds. The shared `spored-instance-role` is deleted only whole: it is kept, with the reason, when it carries an inline policy teardown does not own (it owns `spored-policy`, `spored-policy-v<N>` and `spored-dns-invoke-<hash>`, which spawn's own setup writes, not those a `--iam-role` launch writes), has a managed policy attached that teardown does not own (it owns `AmazonSSMManagedInstanceCore` and spawn's `/spore-host/spored-*` policies, not one a user attached), or sits in an instance profile the plan does not remove; otherwise its inline policies are deleted, its managed ones detached (never deleted with it: a `permanent=true` `spored-policy-v<N>` stays), and the role deleted, all read before the first change. **Never deleted**: `spawn-instance-boundary` and `spore-host/spawn-user-lifecycle` (`pkg/footprintspawn` classes them permanent, and the member role denies `iam:DeletePolicy` on `policy/spore-host/spawn-*`), anything `permanent=true` or `role=service`, anything not tagged `spore-host:managed-by=spawn` (a name or `spawn:managed` alone is no claim: foreign since spawn#1658) or another tool's, AMIs, snapshots, and the objects in a results or staging bucket (an empty bucket goes only past `pkg/bucketsweep`'s grace, as `REAPER_EMPTY_BUCKETS` deletes it). A row deleted is logged `account-idle DELETED account=<id> region=<scope> type=... name=... arn=...` (`DELETED` is what `spawn reaper status` counts as work), every other row `account-idle REAP account=<id> region=<scope> outcome=<gone\|kept\|refused\|skipped\|failed\|stopped\|not-run> type=... name=... arn=... reason=...`, with a summary `account-idle REAP account=<id> region=<scope> deleted=N gone=N kept=N refused=N skipped=N failed=N left_for_now=N lease=<finish\|release\|lost>`. The lease is finished (`Lease.Finish`, then `CloseTableIfEmpty`, which deletes the region's `spore-host-lifecycle` table once no tool's item is left in it) only when every row was deleted, gone, or kept for good (kept, or skipped behind a kept row only); a row refused, failed, stopped or not run, or skipped behind one, releases it instead, so the grace starts over; `lease=lost` means a creator took the lease mid-reap, and it is not given back. The `global` scope is finished only when calque neither left nor deleted anything (`REAPER_CALQUE_IDLE`): when calque deleted something, spawn's plan was read before that and may have kept what calque's resources held, so the lease is released and the next run plans it again. A finished scope has no item, so it is skipped as unmarked until a creator marks it again. `REAPER_DRY_RUN=true` makes `reap` report. **Upgrading a reaper that already has `reap`**: before [#1657] `reap` only reported, so a deploy does not carry it over unasked. `spawn reaper deploy` refuses, before it changes anything, until it is given `--account-idle reap` or `--account-idle report` (an explicit reap is recorded as `REAPER_ACCOUNT_IDLE_REAP_CONFIRMED`, which later deploys carry); `make deploy` refuses a live `AccountIdle=reap` or `CalqueIdle=reap` unless `ACCOUNT_IDLE=reap` or `CALQUE_IDLE=reap` is given, on every deploy, and both print a live reap with `!!!`. The reaper itself runs `reap` as `report` unless `REAPER_ACCOUNT_IDLE_REAP_CONFIRMED` is set (below), and says so (`REAP NOT CONFIRMED: ...`) at start and with each account's lines, so a newer reaper's code deployed onto a function that still has an old `reap` deletes nothing. Counted as `account_idle_reaped`, `_deleted`, `_left_for_now`, `_failed` (each scope with a failure also counts once in `errors`; a row stopped because a creator took the lease is not a failure) and `_finished`, with `_kept` the rows kept for good. It does not arm `REAPER_SELF_REMOVAL`. **Lease unavailable**: a scope no spawn creator has marked (no item, or epoch 0: spawn never ran there, or no one who ran it could write the table) is skipped and not idle-torn-down; so is one whose lease cannot be read (the member role predates the grant). The sweep never creates the table for an account no creator has marked. One mark is enough: `spawn setup-account` marks the `global` scope, so the `global` scope of an account set up with it is judged even when its users cannot write the table, and their launches are then not fenced against its teardown (`spawn doctor` warns them, naming the policy to attach). **Held plans** ([#1684]): while the lease of any of `REAPER_REGIONS` cannot be read, the `global` scope's plan is held, since what is in use there cannot be told; and a scope whose footprint listings failed where they can keep a resource (`pkg/aws` `FootprintGap`: a failed stack, tagged, IAM role or profile, attached-policy, instance-dependency, network-interface or instance-use read; a region's gap holds that region and `global`) is held too. In report mode a held plan is still logged in full, after `account-idle REPORT account=<id> region=<scope> held=true reason="..."`, with `held=true` on every line; with `reap` a held `global` scope is not claimed, and a plan held for an incomplete footprint is released unplanned. The hold lifts by itself once the leases can be read and the listings succeed; the regional scopes are judged as before. A region no creator has marked does **not** hold the `global` scope ([#1743]): that hold never lifted in a real account (users launch in a few regions, and a regional teardown that finishes removes spawn's item, leaving its region unmarked again). Instead every launch whose instance runs on spawn's IAM, created or reused, marks the `global` scope (`lifecyclemark.LaunchScopes`), so the global lease fences a launch in any region. A launch the global lease does not fence (a `--nested-spawn` child, whose role has no lease grant; an older spawn reusing spawn's IAM, which marks only its region; an identity that may not write the table; spawn-ts v0.9.0, which marks `global` whenever its launch has an instance profile but whose mark never refuses, so after its wait it launches into a running teardown) is launched by, or is, a live spawn instance, which keeps `global` active: the global verdict counts a spawn instance in every enabled region, scanned or marked or not, the re-check after the claim sees it, and the deleter reads the instances again right before it deletes each instance profile, role or pool queue (`pkg/teardown`). Only a launch whose instance appears in a region after that read covered it and before the delete is not seen. The infra account (and one the reaper could not identify) is refused first (`GuardTeardown`). Counted as `account_idle_scopes`, `_active`, `_waiting`, `_claimed`, `_released`, `_reported`, `_would_delete`, `_kept`, `_lease_unavailable`, `_refused`, `_held_unmarked` and `_held_incomplete` (`_kept` counts rows as `kept=M` does; `_refused` counts accounts `GuardTeardown` refused, not refused rows, which are in `_kept`; a held plan counts there, not in `_reported`, `_would_delete` or `_kept`: once, as `_held_unmarked` if it is that, the same in both modes ([#1689]); `_held_unmarked` counts a `global` scope held for an unreadable region, and keeps its name from before [#1743], when an unmarked region held it too; under `reap` a held `global` scope is never claimed, so it counts on every run until the hold lifts: alarm on it being non-zero, not on its sum). **A stale lease** ([#1762]): a run that ends holding a lease (the 900 s timeout mid-reap) leaves the scope in use until the lease is 20 minutes stale; the run whose write then ends it (spawn's observation, calque's observation or activation, or a claim) logs `account-idle: account=<id> region=<scope>: stale lease taken over by this run's <observation\|activation\|claim>: held by <owner>, at step "<step>", last heartbeat <time> (...)` (`tool=calque` for calque's item) and counts it once in `account_idle_stale_takeovers` (calque's in `calque_idle_stale_takeovers`). **Time** ([#1839]): the re-check after each claim reads every activity signal of the account again. It reads the regions at once, at most 8 at a time, and calque's footprint likewise, a region to a read; the verdicts are then judged, and their lines logged, in the order a read one region after another gives. Each run logs `account-idle: account=<id> margin phase=<calque\|judged\|<scope>\|done> elapsed=<d> remaining=<d\|none>`, the time since the sweep began and the time left in the invocation: once calque's scope is read, once every scope is judged, at the start of each due scope's turn, and at the end. Template parameter `AccountIdle` / make variable `ACCOUNT_IDLE` / `spawn reaper deploy --account-idle`. The member role (`ttl-reaper-cross-account-role.yaml`) needs the #1654 grants: the lease table by exact name, and read-only footprint and calque reads (pkg/reaperiam `AccountIdleStatements`; `cloudformation:ListStacks` since [#1684], which an unnamed `DescribeStacks` also needs; `cloudformation:ListStackResources` since [#1689], so a stack keeps what it made, and until the role has it every plan in a region with a spore.host stack, and the global one, is held as incomplete). `reap` needs the [#1657] grants as well: `dynamodb:Scan` and `dynamodb:DeleteTable` on the lease table (closing it), `sqs:GetQueueUrl` on `calque-*` queues, and pkg/reaperiam `AccountIdleReapStatements` (spawn's security-group rules, and `spored-instance-role` (its inline policies, detaching its managed ones, the role, and reading its inline policy names) and `spored-instance-profile`, all only when tagged `spawn:managed=true`: `iam:ResourceTag` on the role, `aws:ResourceTag` on the profile, the only resource-tag key IAM defines for an instance profile; `iam:DeletePolicy` on `policy/spore-host/spored-*` only, with `DeletePolicy` and `DeletePolicyVersion` denied on `policy/spore-host/spawn-*` and on any policy tagged `spore-host:permanent=true` or `spore-host:role=service`; and calque's, below; no `ec2:DeleteVolume`, `ec2:TerminateInstances` or `ec2:DisassociateAddress`). The role allows on `spawn:managed=true` and the guard requires `spore-host:managed-by=spawn`; spawn's creators write both, and a resource with one and not the other is kept or fails `AccessDenied`. Redeploy the member role before switching to `reap`: until then each new delete fails `AccessDenied`, is counted failed, and the lease is released |
| `REAPER_CALQUE_IDLE` | `report` | calque's part of the account-idle sweep (calque [#229][calque#229], [#254][calque#254]): `report` logs calque's verdicts (`account-idle REPORT tool=calque ...`) and deletes nothing; `reap` deletes calque's footprint once calque has been idle past the grace. Only `reap` is recognised; anything else is `report`. It acts only while `REAPER_ACCOUNT_IDLE` is `report` or `reap` (`REAPER_DRY_RUN=true` makes `reap` report). **calque's own scope** ([#254][calque#254]): on every run, before spawn's scopes, and whether or not spawn's `global` scope is due or marked at all, the sweep judges calque's lease item, `tool#calque#global` in us-east-1 (the item calque's creators mark, and `calque teardown --mode reap` claims). An item that cannot be read (`_lease_unavailable`), or one in use as read (a calque creator within the hour, a running `calque teardown`, a hold: `tool=calque: in use by its lease: ...; not read or reaped`), counts as calque active, and nothing else is read or written for it: its footprint is not inventoried, and no observation can take a running teardown's lease. Otherwise calque's activity is read: its footprint (`calquefootprint.Inventory`, every enabled region) and its workers, the live instances in every enabled region under an instance profile the footprint lists (`ec2:DescribeInstances` filtered by `iam-instance-profile.arn`, 200 profiles to a query; the footprint lists only instances tagged `calque:managed=true`, which a worker scaled up before calque [#227][calque#227] is not). A reading that finds calque active, and one not made whole (the footprint unread or incomplete, the workers not listed: `; counted active, ...`), restart calque's grace: the item is recorded ACTIVE, its idleSince removed, on the item as the run read it before the footprint (libs `lifecycle.ActivateIfUnchanged`; `tool=calque: active: ...; its grace starts over`). That write takes no lease and never removes a live one: an item changed since the read (a `calque teardown` that claimed it meanwhile, a creator's mark) is left as it is, and calque counts in use for the run (`its item changed since this run read it (...), so it counts in use and nothing is written`); one whose write fails counts as `_lease_unavailable`. So calque is never reaped within a grace of a reading that saw it active or could not see all of it. A whole reading that finds calque idle is recorded as spawn's scopes are (an idle `ObserveDetail`, conditional on the epoch read, which leaves a leased or marked item alone): IDLE, with idleSince set by the first idle run. An observation that made the item again (a `calque teardown` finished it since the read) is undone, the table too if it made that, and nothing is claimed; but only an item exactly as that observation makes it (no epoch, pulse, mark or hold): one a calque creator marked in between is left, the creator's, and counts as calque active, as does an observation that fails. The item as observed is then judged by the timed rules: in use, idle within the grace (`tool=calque: its lease has been idle for ... of the 24h0m0s grace; not reaped`), or due. Under `reap` a due item is claimed exactly as judged, with the grace (`ClaimIfUnchanged`), unless there is no way to delete calque's footprint (`no way to delete calque's footprint here; not claimed`), and the footprint and workers are read again under the claim (anything active, or a listing that failed, releases it); the plan then runs (below) and calque's lease ends by spawn's rule, and a finish that leaves no tool's item in the us-east-1 table closes it. Under `report` no lease is taken: calque's rows, as the run read them, are logged, and its grace restarts (`tool=calque: reported; its grace starts over`) on the item as read again then (`ActivateIfUnchanged`, which takes no lease): an item in use, changed or gone since is left as it is (`reported; in use since ...`, `reported; its item changed since ...`). So an idle calque is reported once per grace, and a `reap` switched on after a report waits a grace from it; a grace whose write fails is an error, and the next run reports again. So calque is reaped a grace after the first run that saw it idle, with spawn present or not. Before [#254][calque#254] its item was observed idle only on spawn's `global` turn, which made that about 48 h when spawn was present, and never in an account where spawn's `global` scope was never marked. calque's turn reads only calque's own signals, not spawn's infra sweeps, pipelines, schedules, pool queues or FSx, which calque does not use. **The cross-tool hold**: calque creates its worker roles with spawn's IAM, so calque's activity as its scope was judged, its item in use or unreadable included, counts for every one of spawn's scopes (`region=<scope>: active: calque: ...`), and calque's item is read again at the re-check after spawn's global claim. **Order**: calque's turn ends before any of spawn's leases is claimed, so the reaper never holds both, and spawn's footprint is read after calque's deletes; spawn's `global` turn then neither runs nor reports calque again in that run. Nothing of spawn's, its IAM included, is planned on calque's behalf: calque's plan is calque's footprint under calque's patterns alone. **Without a calque item** (no calque creator has marked it: a calque older than [#253][calque#253]), calque's turn comes only on the `global` scope's turn, as before: once spawn's global lease is claimed, the account found still idle at the re-check, and the global plan not held; before spawn's global plan, as calque's roles may hold spawn's managed policies. With nothing deletable, nothing is written; otherwise calque's item is observed idle, which creates it, and claimed at once, spawn's grace having passed. Under `report` calque's verdicts are logged with the `global` plan, and nothing is written. An account where neither calque's item nor spawn's `global` scope was ever marked is not reaped: nothing would fence a launch there. From calque [#253][calque#253], calque's creators mark that item before every create, submit, scale-up and launch, so a launch after the observation fails the claim, and one after the claim waits and then refuses; that holds only for users who can write the lifecycle table (`spawn-user-lifecycle`), as for spawn. A calque from before it marks nothing: its launches are fenced only by reading calque's resources, at the verdict, under the claim, and in calque's deleter right before each delete. The plan (`calquefootprint.Patterns`) runs in reap mode under calque's lease, heartbeated before each delete, with `calquefootprint.NewAccountDeleter`, which re-reads each queue, instance profile, role and security group right before its delete, refuses one in use, and has no S3 deleter (calque's objects are left to `calque teardown --bucket`). Never deleted: calque's instances (the TTL sweeps end them), AMIs and snapshots, anything not tagged `spore-host:managed-by=calque` or of a legacy name, `permanent=true` or `role=service`. Logged `account-idle DELETED tool=calque account=<id> region=<r> type=... name=... arn=...` for a row deleted, `account-idle REAP tool=calque account=<id> region=<r> outcome=... type=... name=... arn=... reason=...` for the rest, and `account-idle REAP tool=calque account=<id> deleted=N ... left_for_now=N lease=<finish\|release\|lost>`; calque's lease ends by the same rule as spawn's, and anything calque left (or, under `report`, anything deletable), or anything it deleted in the run, keeps spawn's `global` lease from being finished. Counted as `calque_idle_active`, `_waiting`, `_lease_unavailable`, `_reported`, `_would_delete`, `_claimed`, `_reaped`, `_deleted`, `_left_for_now`, `_failed` and `_finished`, and ([#1786]) `_not_claimed`, a due turn whose claim failed (`tool=calque: not claimed: ...`: a refusal, the item changed since its judgment, which is the fence working; or any other failure, a DynamoDB error, which also counts once in `errors`), and `_released`, a claim released before its plan ran because the re-read under it found calque active or could not read its footprint or list its workers (`tool=calque: active again after the claim (...); released`, `footprint not read after the claim: ...; released`). Both leave calque's resources for a later run. The member role needs calque's [#1657] grants: deletes of `calque-*` roles and instance profiles tagged `spore-host:managed-by=calque` (inline policies deleted, managed ones detached, never deleted), `sqs:DeleteQueue` on `calque-*` queues with that tag, and revoking and deleting `calque-nfs-sg` (`ec2:DescribeSecurityGroupRules`; revokes in a group tagged `spawn:managed=true` or calque's only). calque's own scope needs no further grant: its reads and writes are on the lease table, and its workers are read with `ec2:DescribeInstances`, both of which the member role already has. The reaper runs `reap` as `report` unless `REAPER_CALQUE_IDLE_REAP_CONFIRMED` is set (below), logging `REAP NOT CONFIRMED: ...`. Template parameter `CalqueIdle` (`report`\|`reap`) / make variable `CALQUE_IDLE` / `spawn reaper deploy --calque-idle` (`report`\|`reap`; [#1761]). As with `--account-idle`, `spawn reaper deploy` keeps what is deployed unless given the flag, writes the confirmation only for an explicit `--calque-idle reap`, and refuses, before it changes anything, to carry a `REAPER_CALQUE_IDLE=reap` that no deploy confirmed until it is given `--calque-idle reap` or `--calque-idle report` |
| `REAPER_ACCOUNT_IDLE_REAP_CONFIRMED` | unset | Never set by hand. `REAPER_ACCOUNT_IDLE=reap` deletes only while this is set to something other than blank, `false`, `0`, `no` or `off`; otherwise the reaper runs it as `report` and logs `REAP NOT CONFIRMED` ([#1657]). Before [#1657] `reap` only reported, so a function may carry a `reap` no one meant to delete with. Only a deploy that asks for reap writes it: `spawn reaper deploy --account-idle reap` (the version it deploys; later deploys carry it while the switch stays `reap`, and drop it when it does not), or `make deploy ACCOUNT_IDLE=reap` (template parameter `AccountIdleReapConfirmed`, derived on every deploy, never inherited) |
| `REAPER_CALQUE_IDLE_REAP_CONFIRMED` | unset | The same for `REAPER_CALQUE_IDLE=reap`: written only by a deploy that asks for it, `spawn reaper deploy --calque-idle reap` (the version it deploys; later deploys carry it while the switch stays `reap`, and drop it when it does not; [#1761]) or `make deploy CALQUE_IDLE=reap` (template parameter `CalqueIdleReapConfirmed`) |
| `REAPER_SELF_REMOVAL_REAP_CONFIRMED` | unset | The same for `REAPER_SELF_REMOVAL=reap` ([#1761]): written only by `spawn reaper deploy --self-removal reap` (the version it deploys; later deploys carry it while the switch stays `reap`, and drop it when it does not). Before [#1761] `reap` only reported, so a deploy onto a function that carries an unconfirmed one is refused, before anything is written, until `--self-removal reap` or `--self-removal report` says which. The SAM template has no self-removal |
| `REAPER_ACCOUNT_IDLE_GRACE` | `24h` | How long a scope must be idle before the account-idle sweep reports (or, under `reap`, deletes) its teardown (`24h`, `2d`, ...; unparseable or not positive is `24h`). Also the longest `spawn reaper teardown --if-idle-for` can wait for in a self-hosted reaper's account, since each report restarts it. Template parameter `AccountIdleGrace` / `ACCOUNT_IDLE_GRACE` / `--account-idle-grace` |
| `REAPER_SELF_REMOVAL` | `report` | The self-hosted reaper's removal of itself ([#1655], leave-no-trace). **`report` (the default) logs the plan and never creates or deletes anything**; `reap` ([#1761]) carries it out (**Reap**, below); `off` skips it. Only the reaper `spawn reaper deploy` made (`spawn-ttl-reaper-selfscan`, `REAPER_SCAN_SELF=true`, no `REAPER_ROLE_ARNS`) reads it; the operated reaper never removes itself. When the account-idle sweep has, in one run, claimed, re-checked and reported every scope (each of `REAPER_REGIONS`, each other enabled region where spawn's lifecycle item `tool#spawn#<region>` is marked, and `global`; a scope no creator has marked counts only while nothing in it is active, and does not hold the `global` scope, [#1743]; while a covered region's lease cannot be read the `global` scope is held, [#1684]; a held plan never counts), and the artifact bucket holds nothing but `ttl-reaper/` objects, and the run leaves the `global` scope nothing to do on a later one ([#1761]: under `REAPER_ACCOUNT_IDLE=reap`, the run finished the `global` lease, not released it (a row left for now, calque leaving or deleting anything) or lost it; under `report`, which releases every lease it reports, the run's calque turn deleted nothing: `reaper-selfremoval: account=<id>: not planned: ...` says which), it plans, under the global scope's lease, in this order: the artifact bucket, emptied of its `ttl-reaper/` objects and deleted directly only when tagged `spore-host:managed-by=spawn` and not `spore-host:role=service` (any other is kept and never touched; one holding anything but `ttl-reaper/` objects blocks the plan); then the `spawn-reaper-teardown` schedule group and one-shot EventBridge Scheduler jobs (fixed names, `ActionAfterCompletion=DELETE`, run as `spawn-reaper-teardown-invoke`, never the reaper's own role) that delete the function at +2m, the role's inline and managed policies at +4m and the role at +5m (kept while another region's reaper shares it, or when that cannot be checked), and the log group at +15m, after the last log flush; then, last, both rules' targets, the rules and the invoke permissions. Every step is logged as `reaper-selfremoval REPORT step=<i>/<n> action=... how=<direct\|one-shot\|kept> offset=+<d> target=<api> resource=<arn>`, with a summary `reaper-selfremoval REPORT account=<id> region=<r> steps=N one_shots=M ...`. Because each report restarts its scope's grace, a scope that comes due while another is still inside its grace (and nothing is active) is held, logged, until every scope is due, so they line up in one run. **Regions it does not scan** ([#1830]): spawn marks the lifecycle item of every region it launches in, and its CLI last mile never declares a scope idle, so an item outside `REAPER_REGIONS` would outlive the reaper. Each run therefore reads spawn's item in every enabled region outside `REAPER_REGIONS` (one `dynamodb:GetItem` a region, already granted on the lease table in any region; a missing table is no item). A region where it is marked (epoch > 0, the sweep's own rule) is judged for the run as a scanned region is: its signals, its lease and grace, its footprint and plan, and under `REAPER_ACCOUNT_IDLE=reap` the deletes of that plan, its finish and its table's close (the `us-east-1` table stays, [#1827]); it is logged `account-idle: account=<id> region=<r>: spawn is marked in this region, which the reaper does not scan: judged with the scanned regions ...`. A region whose item cannot be read, or a run in which the enabled regions cannot be listed, holds the removal (`reaper-selfremoval: account=<id>: not planned: spawn's lease could not be read in <regions>, which this reaper does not scan, so spawn may be marked there`), not the `global` scope. A region never marked holds nothing. With `REAPER_SELF_REMOVAL=off`, and for the operated reaper, nothing more is read. **Reap** ([#1761]): it acts only while `REAPER_SELF_REMOVAL_REAP_CONFIRMED` confirms it and spawn's own sweep deletes (`REAPER_ACCOUNT_IDLE=reap`, confirmed, and not `REAPER_DRY_RUN`): a reaper that only reports spawn's footprint would leave it behind for good. Otherwise it reports, saying why (`reaper-selfremoval: account=<id> region=<r>: REAPER_SELF_REMOVAL=reap, but it reports: ...`); `REAPER_ACCOUNT_IDLE=reap` alone never arms it. The run that plans the removal carries it out at once, in the plan's order, under the global lease, with its heartbeat before every call, and logs each step as `reaper-selfremoval REAP account=<id> region=<r> step=<i>/<n> action=... result=<done\|already\|failed\|stopped\|uncertain\|not-run\|kept> name=... resource=...`. Every step is idempotent: not found, or a group or job that exists, is success. The first job created is the point of no return: it deletes the function at +2m, before the schedule's next run, and the reaper's role cannot delete a job. Before it (the bucket, the group, the first job), a step that fails or is refused, or a heartbeat that finds the lease taken by a creator, stops the run: no job exists, the rules still invoke the reaper, which stays, and the `global` lease is released, not finished, so the removal is planned again a grace later (`... stopped before the point of no return: ...`). After it, every remaining step is attempted whatever an earlier one did, so that no rule is left invoking a deleted function; one that fails is logged (`removed, but N step(s) failed or could not be confirmed after the point of no return ...`), and `spawn reaper teardown` removes what it left. A first job whose create fails is settled before the run counts as stopped, as Scheduler may have made it and lost the answer: the create is retried once, after a heartbeat (a ConflictException is the job there), and else the job is read (`scheduler:GetSchedule`, the footprint scan's read); found, the run goes on (`note=...`), and when neither can tell it goes on as if the job existed (`result=uncertain`), as a reaper left in place but no longer invoked is the lesser harm and `spawn reaper teardown` finds it. The bucket is read again right before its deletes, and one written into, re-tagged, or whose tags cannot be read since the plan is refused, not emptied; only `ttl-reaper/` keys are deleted, each call naming the account as `ExpectedBucketOwner`. The steps up to the first job have 60 s, each of the two calls that settle a failed first create 10 s, and the steps after the first job a fresh 60 s of their own, so a slow bucket cannot leave the rules no time; the removal starts only with all 140 s of the invocation left, and creates the first job only while what follows it still has its 80 s (otherwise it stops before the point of no return, not an error). Under reap, a removal that is held, not planned or stopped releases the `global` lease the sweep would finish (a finished scope is not judged again until a creator marks it, and the removal is planned only on its turn), and a regional lease the reap released, lost, or could not finish holds the removal ([#1832]), as calque's does when its turn (on its own item or on spawn's global turn) lost or could not finish it (`not planned: calque: its lease ...`). It needs, on `spawn reaper deploy`'s role only: `s3:ListBucket`, `s3:GetBucketTagging` and `s3:DeleteBucket` on the artifact bucket and `s3:DeleteObject` on its `ttl-reaper/*` (a `--bucket` bucket by its exact name; the default of every region as `spawn-reaper-artifacts-<account>-??-*-?`, a region's shape, as the one account-wide role serves every region's reaper); `events:RemoveTargets` and `events:DeleteRule` on its two rules; `lambda:GetFunction` and `lambda:RemovePermission` on its function; `scheduler:CreateScheduleGroup` and `scheduler:TagResource` on the group and `scheduler:CreateSchedule` in it; `iam:PassRole` of the invoke role, to Scheduler only; and an explicit Deny of those deletes on anything tagged `spore-host:role=service`. Never `scheduler:DeleteSchedule`, nor its function, log group or role. Counted as `self_removal_planned`, `_one_shots`, `_blocked`, `_removed` (past the point of no return), `_failed` and `account_idle_held`. `spawn reaper deploy --self-removal`. The invoke role and the group are left once the jobs have run: residue for the lazy last mile (libs#78); `spawn reaper teardown` removes both |
| `REAPER_SPOT_REQUESTS` | `report` | The orphaned persistent **Spot request** sweep ([#950]). Cancels spawn-tagged persistent requests whose instance is terminated or gone, has been replaced (EC2 launched a new instance after the original was terminated outside spawn) or has expired, and terminates a replacement after cancelling its request. A request whose original instance is alive is left to the instance scan: the request's own `spawn:ttl-deadline` goes stale after `spawn extend`, and cancelling would strand a stopped instance. An untagged replacement is outside the tag-scoped terminate grant. It is reported as `SPOT REPLACEMENT NOT TERMINATED` (alarmed, and posted to `REAPER_NOTIFY_URL` once) with the account, a `describe-instances` check that the instance is the request's, and the `terminate-instances` command. No IAM condition key ties an instance to its Spot request, so this needs a person ([#984]). `report` / `reap` / `off` as for `REAPER_NET_RESOURCES`, and `REAPER_DRY_RUN` always wins |
| `ACCOUNTS_TABLE` | `spore-portal-accounts` | The portal registry supplying the expiry verdict. Read-only: the reaper only `Scan`s it, and the prober owns every write |

If neither `REAPER_ROLE_ARNS`/`EC2_ROLE_ARN` nor `REAPER_SCAN_SELF=true` is set,
the reaper falls back to scanning its own account (never a silent no-op).

## Deploy

### 1. Cross-account role in EACH spore-launching account

Deploy the role template in every account where spawn launches spores (e.g.
spore-host-dev 435415984226, plus any others):

```bash
aws cloudformation deploy \
  --template-file ../../deployment/cloudformation/ttl-reaper-cross-account-role.yaml \
  --stack-name spawn-ttl-reaper-ec2 \
  --region us-east-1 \
  --capabilities CAPABILITY_NAMED_IAM
```

No `--parameter-overrides` is needed for a spore.host deployment: `ReaperAccountId`
defaults to the infra account (966362334030) and `ReaperRoleNamePattern` to
`spawn-ttl-reaper-*`. For a self-hosted reaper, pass your own infra account:

```bash
  --parameter-overrides ReaperAccountId=<your-infra-account-id>
```

This step used to be documented as `--parameter-overrides
ReaperLambdaRoleArn=<reaper-lambda-role-arn>`, and **that parameter does not
exist** — the template declares `ReaperAccountId`, `ReaperRoleNamePattern`,
`RoleName` and `TagPrefix`, so CloudFormation rejects the documented command
outright. The instruction predated #476, which deliberately replaced the exact
role ARN with a name PATTERN: the reaper's role is generated with a random suffix,
so a trust naming it exactly breaks the moment that stack is recreated, for every
onboarded account at once, with the failure mode "expired instances are no longer
terminated".

**There is no longer a chicken-and-egg ordering.** The old text said to deploy the
Lambda first, read its `FunctionRoleArn`, then deploy the roles — which followed
from naming the ARN. With a pattern the trust does not reference a principal that
has to exist yet, so this template can be deployed first, or in either order.

### 2. Reaper Lambda in the infra account (spore-host-infra, 966362334030)

Pass all per-account role ARNs as a comma-separated `RoleArns`:

```bash
# Start in dry-run; flip to enforce after verifying.
make deploy DRY_RUN=true NOTIFY_URL=https://hooks.slack.com/services/... \
  ROLE_ARNS='arn:aws:iam::435415984226:role/spawn-ttl-reaper-ec2,arn:aws:iam::<other-acct>:role/spawn-ttl-reaper-ec2'
# After verification:
make deploy DRY_RUN=false NOTIFY_URL=https://hooks.slack.com/services/... ROLE_ARNS='...'
```

**You only need to pass what you want to change.** `make deploy` reads the live
stack's parameters first and inherits anything you do not specify, so redeploying
to pick up new code is just `make deploy` — it reports `deploy changes no
parameters (code only)` and leaves every setting as-is.

That was not always true. Until spawn#650 the Makefile asserted all of its own
`?=` defaults on every run, so a plain `make deploy` against the armed production
stack would have set `DryRun=true` — **disarming the reaper**, silently, since it
keeps running and reporting and merely stops terminating anything. It would also
have turned `DnsSweep` off, blanked the DNS zone/domain, and detached
`AlarmTopicArn` so every failure alarm fired into nothing. The examples below pass
things explicitly, which is still correct and still the way to *change* a setting;
they are no longer the only way to *keep* one.

DNS teardown (#247) and the reconciliation sweep (#438) are off unless their
parameters are passed — the sweep is opt-in on top of a configured zone, so both
DNS knobs are needed:

```bash
make deploy DRY_RUN=false ROLE_ARNS='...' \
  DNS_ZONE_ID=Z0341053304H0DQXF6U4X DNS_DOMAIN=spore.host DNS_SWEEP=true
```

To also cover custom zones (#1065), add `DNS_EXTRA_ZONE_IDS=<zone-id>[,<zone-id>…]`.

`ROLE_ARNS` must list **every** account that has records under the zone. The sweep
is per-account (it derives each `{base36}` subdomain from the account ID), so an
account absent from `ROLE_ARNS` is never reconciled and its orphaned records
persist indefinitely — exactly the leak #438 set out to close.

Because that absence used to be silent, the sweep also emits an
**unmanaged-subdomain report** ([#457]): it walks the zone once per run, decodes
each `{base36}` label back to an account ID, and logs any subdomain whose account
is not in `ROLE_ARNS`. Left alone, the hazard is that a released public IP returns
to the EC2 pool, so an abandoned A-record eventually resolves to an unrelated
instance. Counted in the summary as `DNSUnmanagedSubdomains` /
`DNSUnmanagedRecords`.

Each line carries the **portal registry's verdict** on that account ([#466]):

```
UNMANAGED subdomain 4zlw3a1t.spore.host (account 390967728545) — 1 record(s);
  registry status "active" — not eligible for expiry (#457)
```

## DNS expiry (#466)

The report above originally deleted nothing, and said why: an unmanaged subdomain
is ambiguous — an account that uninstalled and left records, or a live one someone
forgot to add to `ROLE_ARNS` — and the two are indistinguishable *precisely
because we lack the credentials*, since `DescribeInstances` is how emptiness is
proven.

The portal's [`account-prober`](https://github.com/spore-host/spore-host/tree/main/lambda/portal-account-prober)
holds credentials the registry knows about (`spore-portal-onboard`, a different
role from the reaper's `spawn-ttl-reaper-ec2`) and does prove it across every
region, writing the result to `spore-portal-accounts`. So for an account **in the
registry** the ambiguity is resolvable, and `accountlifecycle.DNSExpiryEligible`
is the verdict:

| Registry status | Eligible | Why |
|---|---|---|
| `dormant` | **yes** | reachable *and* provably empty for N days — emptiness established through a working role |
| `offboarded` | **yes** | a human stated the intent |
| `active` | no | the account is in use |
| `unreachable` | no | #457 trap 2: the role we would verify through is gone, so emptiness can no longer be proven. Needs a human, not a longer wait |
| absent / unreadable | no | the prober has no opinion, so the original ambiguity stands in full |

The verdict is **always reported**. Acting on it needs `REAPER_DNS_EXPIRE=true` on
top of the sweep's own opt-in:

```bash
make deploy DRY_RUN=false ROLE_ARNS='...' \
  DNS_ZONE_ID=Z0341053304H0DQXF6U4X DNS_DOMAIN=spore.host DNS_SWEEP=true \
  DNS_EXPIRE=true ACCOUNTS_TABLE_KEY_ARN=arn:aws:kms:us-east-1:966362334030:key/...
```

Two switches rather than one because `DNS_SWEEP` is already on in production:
folding expiry into it would make an existing flag destructive on upgrade for a
class of records it has never touched. And the cost of being wrong is asymmetric —
`spored` registers DNS **once, at boot** (`pkg/agent/agent.go`), with no periodic
re-registration, so a wrongly deleted A-record **never self-heals**. The spore
keeps running and is simply unreachable by name until it reboots.

What expiry deletes: only the `A`-records under that subdomain, never the [#121]
friendly CNAMEs (they alias the A-record and carry no IP — a dangling CNAME
resolves to nothing, whereas a stale A-record resolves to a stranger's box).

```
EXPIRING subdomain 4zlw3a1t.spore.host (account 390967728545) — 2 record(s);
  registry status "dormant" — ELIGIBLE for expiry (since …, last probed 1h0m0s ago) (#466)
DNS expiry: deleted A-record box1.4zlw3a1t.spore.host -> 54.1.2.3 (account eligible for expiry)
```

Summary fields: `DNSExpiryEligible` / `DNSExpiryIneligible` (verdicts) and
`DNSExpiredRecords` (records deleted, or would-delete under dry-run).
**Eligible-but-not-Expired is the normal, healthy reading** — it means the verdict
exists and the flag is off.

The reaper holds `dynamodb:Scan` on the registry and nothing else — no
`UpdateItem`, no `PutItem`. That the reaper *cannot write* the table is what makes
it impossible for a reaper bug to manufacture the eligibility it then acts on. If
the `Scan` fails, or the account has no row, expiry refuses and says so
(`no registry verdicts available … nothing was deleted`).


## DNS leases

The DNS sweep and DNS expiry both work by asking about the instance behind a record,
and both need credentials in the account that owns it. For an account the reaper does
not cover, neither can run, and a record left by an instance that was terminated
abruptly — console, spot reclaim, crash, anything that skips spored's cleanup — keeps
pointing at its IP after AWS hands that IP to someone else.

A **lease** lets the zone answer instead. A spored that supports it re-registers about
hourly, and the DNS updater stamps each registration's time into a TXT record,
`_spore-lease.<record>`, written atomically with the A-record and only under the
SigV4-verified caller's own namespace. A record whose lease has gone unrenewed for six
hours has been abandoned by its owner.

What the reaper does with that, in order of how much it matters:

- **Reports always.** `dns_leases_stale` is what arming would expire; `dns_leases_orphaned`
  is leases whose A-record is already gone.
- **Acts only with `REAPER_DNS_LEASE_EXPIRE=true`**, which arrives off.
- **Only for accounts it does not cover.** Where the reaper has credentials, the
  `DescribeInstances` sweep is authoritative, and a stale lease there most likely means a
  hung spored on a live instance. `dns_leases_covered` counts those, untouched.
- **Never a record without a lease.** Every spored released before leases registers
  once and never renews; the updater writes no lease for it, and clears an inherited one
  if a non-renewing client re-registers a name, so such records behave exactly as before.
- **Never an unparseable lease.** It is reported and left.
- **Re-reads the lease immediately before deleting**, so a renewal that lands mid-run wins.
- **A-records and the lease only**, never the alias CNAMEs — a dangling CNAME resolves to
  nothing, a dangling A-record resolves to a stranger.

A wrongly expired record self-heals: its spored re-registers within the hour.

## Failure observability ([#469])

The reaper's value is that it still reaps when `spored` is dead. That guarantee is
only as good as our ability to notice when **the reaper** is the thing that is dead
— and until #469 it could not be noticed at all:

- `handler` always returns `nil`, so the Lambda `Errors` metric never moved no
  matter how many scans failed.
- `Summary` went to one log line and was returned to EventBridge. Nothing read it.
- The Slack webhook fires **only on a successful reap**. No failure path notified.
- There were no metric filters and no alarms on this function.

Every field in `Summary` except `Errors` counts something that *happened*. `Errors`
alone says a scan did **not** happen — and it was pinned permanently nonzero by one
uninstalled account (11 regions × 6 runs/hour = 66/hour, forever), so it could not
distinguish *"nothing needed reaping"* from *"the reaper could not look."* That is
the same blindness #65 created the reaper to prevent, one layer up.

### What changed

Failures are now classified (`failures.go`) and aggregated **per account**, because
credentials are per account — the same role either works in every region or is
refused in every region, so eleven identical `AccessDenied`s are **one**
observation:

| Field | Counts |
|---|---|
| `Errors` | **operational** failures only — throttles, timeouts, outages. Things that mean *investigate this* and usually clear on their own |
| `AccountsDenied` | accounts whose role refused us in **every** region — one per account, not per region |
| `FSxAccountsDenied` | accounts that refused **every** FSx call — a separate grant, so this fires even when the instance scan succeeded ([#212]) |

A denial contributes **0** to `Errors`. It is not discarded — it gets its own field
and its own alarm, so it becomes *louder*, not quieter.

An account denied everywhere is **still attempted every run**. The reaper's role ARN
embeds a CloudFormation-generated physical ID, so recreating the stack changes the
suffix and breaks *every* customer's trust policy at once ([#457]) — which looks
identical, from the inside, to the whole customer base uninstalling simultaneously.
Quiescing means *not counting it as a surprise*, never *stopping the attempt*.

### Sentinel log lines and alarms

Three fixed strings exist **so they can be alarmed on**. Their spelling is a
contract with the metric filters in `template.yaml`; `TestSentinelSpellingsAreStable`
turns a rename into a build failure rather than a silently disarmed alarm.

| Sentinel | Alarm | Window | Means |
|---|---|---|---|
| `REAPER REACHED NO ACCOUNTS` | `…-reached-no-accounts` | 2×1h | **The one that matters.** Zero accounts reached: nothing was reaped, and over-deadline instances may be running with nothing left to stop them. Investigate **our** side first — execution role, the [#457] role-ARN suffix, `EC2_EXTERNAL_ID` |
| `REAPER ACCOUNT UNREACHABLE` | `…-account-unreachable` | 1×24h | One account's role refuses us everywhere. Chronic, not acute — the rest of the fleet is fine. Fix the role or remove it from `ROLE_ARNS` |
| `REAPER FSX UNREACHABLE` | `…-fsx-unreachable` | 1×24h | An account refuses every FSx call, so orphaned filesystems accrue cost unreclaimed. Usually its instance scan works fine — that combination is [#212] |
| `SPORED NOT CHECKING IN` | `…-spored-quiet` | 3×1h | A **running** instance stopped refreshing `spawn:last-heartbeat`, so `spored` started and then died — its in-instance TTL, idle and cost limits are no longer being enforced and this reaper is the only thing left that will stop it. The one sentinel here about the *agent* rather than the reaper's own reach. Never a reap trigger: a wedged agent on a healthy workload is a diagnosis, not a deadline ([#682]) |
| `account-idle REAP … failed=N left_for_now=` with N ≥ 1 (a regex) | `…-account-idle-reap-failed` | 1×1h | The account-idle sweep's reap left a row failed: a delete or its re-check failed, or a heartbeat failed for a reason other than losing the lease. The per-scope summary line's `failed=` is that scope's share of `account_idle_failed` (or calque's `calque_idle_failed`), so this also counts the stopped rows a pattern on `outcome=failed` would miss. Usually a member role that predates the reap grants; the rows say which ([#1762]) |
| *(none — `AWS/Lambda` `Errors`)* | `…-invocation-errors` | 1×1h | The run died outright (panic, 900s timeout, OOM, bad deploy) and so emitted **none** of the sentinels above. Without this, the loudest failure would be the quietest signal |
| *(none — `AWS/Lambda` `Invocations`)* | `…-not-invoked` | 1×30m, `TreatMissingData: breaching` | The reaper wasn't invoked **at all** — not "ran and failed," but never started (disabled EventBridge rule, deleted schedule, concurrency set to 0, or the function deleted). The four alarms above all use `TreatMissingData: notBreaching`, correctly, but that means "not running" produces zero breaching datapoints anywhere else in this table — this is the one alarm here where absence of data IS the failure ([#475]) |

Deploy parameters: `ALARMS_ENABLED` (default **`true`** — unlike the other flags,
which change what the reaper *does*; this only changes what it *reports*) and
`ALARM_TOPIC_ARN` (optional SNS topic).

```bash
make deploy ALARM_TOPIC_ARN=arn:aws:sns:us-east-1:966362334030:spore-host-alerts ...
```

An alarm with no topic is visible in the console but pages no one, which only helps
someone who already suspected a problem and went looking — the state this change
exists to fix.

When the portal registry is configured, a denied-account line carries the registry's
status as **corroboration only**. It describes a *different role*
(`spore-portal-onboard`, which trusts phone-home) than the one that just refused us
(`spawn-ttl-reaper-ec2`, which trusts this Lambda); either can be healthy while the
other is broken. It is a second opinion about a different door, never a gate. The
registry is read at most once per run, and not at all when no account was denied.

Deliberately **not** done: no consecutive-failure counter (a stateless Lambda has
nowhere to keep "K consecutive runs"), and `handler` still returns `nil` — making it
error would mark runs failed that did real work and would change EventBridge retry
behaviour. The explicit alarms are the honest mechanism.

## Verify

```bash
# Invoke on demand (instead of waiting for the schedule). The function runs one
# invocation at a time (ReservedConcurrentExecutions: 1, #1762), so this fails with
# TooManyRequestsException while a scheduled run is in progress; retry after it ends.
aws lambda invoke --function-name spawn-ttl-reaper-production /dev/stdout
# Watch logs:
make logs
```

Dry-run logs `WOULD reap i-… — ttl-deadline (age …)`; enforce logs `REAPED i-…`.

The init line reports which features are actually live — check `dns-sweep=true`
there before trusting that #438 is running, and `dns-expire=true` for #466:

```
ttl-reaper initialized (accounts=[…], …, dry-run=false, …, dns-sweep=true, dns-expire=false)
```

`REAPER_DNS_EXPIRE=true` with the sweep off logs `expiry disabled (it runs inside
the sweep)` and reports `dns-expire=false` — the walk expiry acts on happens inside
the sweep, so it would otherwise look enabled while reaching no candidate.

A sweep that finds an orphan logs `DNS sweep: deleted orphaned A-record
name.{base36}.spore.host -> 1.2.3.4 (no live instance)` (`WOULD delete` in
dry-run) and counts it in the summary's `DNSScanned`/`DNSReaped`. A sweep whose
live-instance scan errored logs `aborting sweep for this account` and deletes
nothing — by design, since a partial live set could orphan a healthy record.

[#121]: https://github.com/spore-host/spawn/issues/121
[#212]: https://github.com/spore-host/spawn/issues/212
[#457]: https://github.com/spore-host/spawn/issues/457
[#466]: https://github.com/spore-host/spawn/issues/466
[#469]: https://github.com/spore-host/spawn/issues/469
[#475]: https://github.com/spore-host/spawn/issues/475
[#682]: https://github.com/spore-host/spawn/issues/682
[#685]: https://github.com/spore-host/spawn/issues/685
[#1621]: https://github.com/spore-host/spawn/issues/1621
[#1623]: https://github.com/spore-host/spawn/issues/1623
[#661]: https://github.com/spore-host/spawn/issues/661
[#950]: https://github.com/spore-host/spawn/issues/950
[#1232]: https://github.com/spore-host/spawn/issues/1232
[#1186]: https://github.com/spore-host/spawn/issues/1186
[#1287]: https://github.com/spore-host/spawn/issues/1287
[#1300]: https://github.com/spore-host/spawn/issues/1300
[#1378]: https://github.com/spore-host/spawn/issues/1378
[#1301]: https://github.com/spore-host/spawn/issues/1301
[#1351]: https://github.com/spore-host/spawn/issues/1351
[#1398]: https://github.com/spore-host/spawn/issues/1398
[#1359]: https://github.com/spore-host/spawn/issues/1359
[#984]: https://github.com/spore-host/spawn/issues/984
[#65]: https://github.com/spore-host/spawn/issues/65
[#71]: https://github.com/spore-host/spawn/issues/71
[#76]: https://github.com/spore-host/spawn/issues/76
[#990]: https://github.com/spore-host/spawn/issues/990
[#187]: https://github.com/spore-host/spawn/issues/187
[#247]: https://github.com/spore-host/spawn/issues/247
[#438]: https://github.com/spore-host/spawn/issues/438
[#1654]: https://github.com/spore-host/spawn/issues/1654
[#1655]: https://github.com/spore-host/spawn/issues/1655
[#1657]: https://github.com/spore-host/spawn/issues/1657
[calque#227]: https://github.com/spore-host/calque/issues/227
[calque#229]: https://github.com/spore-host/calque/issues/229
[calque#253]: https://github.com/spore-host/calque/pull/253
[calque#254]: https://github.com/spore-host/calque/issues/254
[#1684]: https://github.com/spore-host/spawn/issues/1684
[#1689]: https://github.com/spore-host/spawn/issues/1689
[#1743]: https://github.com/spore-host/spawn/issues/1743
[#1705]: https://github.com/spore-host/spawn/issues/1705
[#1762]: https://github.com/spore-host/spawn/issues/1762
[#1761]: https://github.com/spore-host/spawn/issues/1761
[#1786]: https://github.com/spore-host/spawn/issues/1786
[#1795]: https://github.com/spore-host/spawn/issues/1795
[#1800]: https://github.com/spore-host/spawn/issues/1800
[#1802]: https://github.com/spore-host/spawn/issues/1802
[#1827]: https://github.com/spore-host/spawn/issues/1827
[#1830]: https://github.com/spore-host/spawn/issues/1830
[#1832]: https://github.com/spore-host/spawn/issues/1832
[#1839]: https://github.com/spore-host/spawn/issues/1839
