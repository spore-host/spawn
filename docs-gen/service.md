## `spawn service`

Launch an instance, run a long-lived HTTP service on it, and open a local
tunnel to whatever port the service chose (spawn#409).

The service must print exactly one JSON readiness line to stdout when it starts
serving:

  {"event":"ready","addr":"127.0.0.1:54321","provenance":{"sourceHash":"…"&#125;&#125;

  event   discriminator, so ordinary log lines are ignored
  addr    the address the service ACTUALLY bound, after :0 resolution
  token   optional access credential, carried into the printed URL

The service picks its own port — only it knows what is free — and announces it,
so spawn never polls and hopes. spawn appends "--addr 127.0.0.1:0" to your command
(change it with --addr-args) and forwards a local port to the announced address.

spawn holds the tunnel until you interrupt it or the instance's lifetime ends,
then terminates the instance. The service listens on the instance's loopback and
is reachable only through the tunnel — it is never exposed to the internet.

Put spawn's flags FIRST and separate your command with "--". Everything after the
"--" belongs to your service, including its own flags. Without the separator,
anything dash-shaped in your command is read as a flag to spawn — so
"spawn service python3 -m app.serve" fails with "unknown shorthand flag: 'm'",
naming a flag you never passed to spawn.

Examples:
  # Launch an instance, upload a binary, serve it, tunnel to it
  spawn service --instance-type m7i.large --upload ./my-server --ttl 2h -- ./my-server

  # A command with its own flags — this is why the "--" matters
  spawn service --instance-type m7i.large --ttl 1h -- python3 -m myapp.serve

  # A service whose address flag isn't --addr: say how to pass it
  spawn service --instance-type m7i.large --ttl 1h --addr-args "--listen 127.0.0.1:0" -- ./my-server
  spawn service --instance-type m7i.large --ttl 1h -- node --enable-source-maps server.js

  # Run something already baked into the AMI
  spawn service --instance-type m7i.large --ttl 30m -- /opt/tools/dashboard

  # Use an instance that is already running (it is not terminated afterwards)
  spawn service --host my-box --upload ./my-server -- ./my-server

  # Preview without launching
  spawn service --instance-type m7i.large --ttl 1h --dry-run -- ./my-server

Full contract, including how to make a binary spawnable:
https://github.com/spore-host/spawn/blob/main/docs/service-readiness-contract.md

```
spawn service [flags] -- <command> [args...]
```

**Flags:**

| Flag | Short | Type | Default | Description |
|------|-------|------|---------|-------------|
| `--addr-args` |  | string | `--addr 127.0.0.1:0` | Arguments telling the service where to listen; pass an empty string to append nothing |
| `--allow-block-public-access` |  | bool |  | Launch even when spawn refuses because VPC Block Public Access blocks the instance's public IP: before anything is created spawn reads the region's BPA mode and exclusions, and refuses a launch with a public IP into the default VPC as AWS creates it when no exclusion opens it, since the instance would retire at boot (new Isengard and Merlon accounts are created with block-ingress). Anywhere else, and for --no-public-ip, spawn only warns, and this flag changes nothing. What BPA blocks is still printed. See https://github.com/spore-host/spawn/blob/main/docs/account-prerequisites.md#vpc-block-public-access |
| `--ami` |  | string |  | AMI to launch (default: the recommended AMI for the instance type) |
| `--boot-timeout` |  | duration | `0s` | How long to wait for the readiness line (default 2m; raise it for a service that does heavy work before serving) |
| `--dry-run` |  | bool |  | Print the plan without launching anything |
| `--host` |  | string |  | Run on an instance that is already running (name or instance ID); it is not terminated afterwards |
| `--idle-timeout` |  | string |  | Terminate the instance after this much idleness (e.g. 30m) |
| `--instance-type` |  | string |  | EC2 instance type to launch (required unless --host is given) |
| `--key` |  | string |  | SSH private key (default: the instance's launch key) |
| `--local-port` |  | int |  | Local port for the tunnel (default: a free port) |
| `--name` |  | string |  | Name tag for the instance (default: spawn-service) |
| `--open` |  | bool |  | Open the service URL in a browser once it is ready |
| `--remote-path` |  | string |  | Where --upload lands on the instance (default: /tmp/spawn-service-bin) |
| `--security-group-ids` |  | stringSlice |  | Security groups for the instance |
| `--spot` |  | bool |  | Launch as a spot instance (cheaper; an interruption ends the service) |
| `--subnet-id` |  | string |  | Subnet to launch into |
| `--ttl` |  | string |  | Terminate the instance after this long (e.g. 2h). With no --ttl and no --idle-timeout, a 1h idle timeout is applied |
| `--upload` |  | string |  | Local file to copy to the instance before starting (usually the service binary) |
| `--user` |  | string |  | SSH user (default: the instance's spawn:local-username tag, else ec2-user) |

