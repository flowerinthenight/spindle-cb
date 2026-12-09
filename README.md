[![main](https://github.com/flowerinthenight/spindle-cb/actions/workflows/main.yml/badge.svg)](https://github.com/flowerinthenight/spindle-cb/actions/workflows/main.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/flowerinthenight/spindle-cb.svg)](https://pkg.go.dev/github.com/flowerinthenight/spindle-cb)

> [!IMPORTANT]
> The `v3` branch (default) targets ClockBound v3 (`main` / `3.0.0-rc.0`+) of the [ClockBound daemon](https://github.com/aws/clock-bound) and aligns with [spindle v3](https://github.com/flowerinthenight/spindle) locking semantics, API, and TLA+ safety invariants. For the legacy ClockBound 2.0 / spindle v2 version, see the `main` branch.

## spindle-cb

A distributed locking library (port of [spindle v3](https://github.com/flowerinthenight/spindle)) built on [aws/clock-bound](https://github.com/aws/clock-bound) and PostgreSQL / Aurora DSQL for **AWS environments**. For GCP environments, use the Cloud Spanner-based [spindle](https://github.com/flowerinthenight/spindle) instead.

Production deployments require the [ClockBound daemon](https://github.com/aws/clock-bound) (AWS EC2/EKS) and [CGO](https://pkg.go.dev/cmd/cgo) via [clockbound-ffi-go](https://github.com/flowerinthenight/clockbound-ffi-go). For high-availability leader safety matching Cloud Spanner, back PostgreSQL with synchronous/RPO=0 storage such as **Amazon Aurora DSQL** (serverless, active-active across 3 AZs, with no idle instances to pay for), **Amazon Aurora PostgreSQL**, or **Amazon RDS for PostgreSQL (Multi-AZ)**.

## Use cases

A primary use case for `spindle-cb` is [leader election](https://en.wikipedia.org/wiki/Leader_election): ensuring a single host, node, or pod leads a cluster and failing over cleanly when that leader stops or crashes.

If you need a more complete package for fleet orchestration (cluster membership tracking, member-to-leader `Send()`, and cluster-wide `Broadcast()`), use **[hedge-cb](https://github.com/flowerinthenight/hedge-cb)** instead of calling `spindle-cb` directly. `hedge-cb` is built on top of `spindle-cb` and handles both leader election and cluster coordination.

> [!NOTE]
> **A note on costs**: If you do not already have an Amazon RDS (Multi-AZ) or Aurora PostgreSQL database to share, **Amazon Aurora DSQL** is the cheapest RPO=0 option for `spindle-cb` and `hedge-cb`. Aurora DSQL is fully serverless with no instances to provision or pay for when idle, includes a permanent monthly free tier of **100,000 DPUs** and **1 GB-month** of storage, and bills **$8.00 per 1 million DPUs** (US East; varies slightly by region) plus **$0.33 per GB-month** beyond the free tier. For a single lock row with a 10s to 30s lease, typical usage costs **$0 to a few dollars per month**, which is significantly cheaper than a dedicated Multi-AZ RDS/Aurora instance (~$50+/month), Cloud Spanner 100 PUs (~$60 to $127/month), or a 3-node etcd, ZooKeeper, or Consul cluster.

### Key Correctness Properties (v3 Parity)

* **Single-statement atomic acquire/takeover:** Uses PostgreSQL `INSERT ... ON CONFLICT (name) DO UPDATE ... WHERE owner = EXCLUDED.owner OR lease_until <= $earliest RETURNING token`.
* **Sound ClockBound interval math (fail closed):** Never collapses `[Earliest, Latest]` into a midpoint and never consults PostgreSQL's server wall clock. Leaders stay active only while `cb.Latest < lease_until - buffer`; challengers take over only when `cb.Earliest >= lease_until`. Any ClockBound error or non-`SYNCHRONIZED` status immediately fails closed and drops leadership.
* **Strictly monotonic `BIGINT` fencing tokens:** Every acquisition, takeover, heartbeat, and graceful release atomically increments `token = token + 1` in PostgreSQL. Graceful release expires `lease_until = 0` in place instead of deleting the row so `token` never resets.
* **CAS heartbeats and leader context cancellation:** Heartbeats enforce `WHERE name = $2 AND owner = $3 AND token = $4 AND lease_until > $5`. Losing the CAS, expiring locally, or losing clock sync cancels the leader callback's `context.Context`.
* **Formal verification:** Includes [spindle_tla.tla](./spindle_tla.tla) and [spindle_tla.cfg](./spindle_tla.cfg) specifying `UniqueTokens`, `AtMostOneDBLeader`, `ValidDBToken`, `MutualExclusion`, and `MonotonicDBToken` under bounded ClockBound uncertainty (`Epsilon`) and clock-sync faults.

## Usage

Create the lock table beforehand (or pass `spindle.WithEnsureTable(true)` if the database role has `CREATE` privileges):

```sql
CREATE DATABASE spindle;

CREATE TABLE locktable (
    name        TEXT PRIMARY KEY,
    owner       TEXT NOT NULL,
    token       BIGINT NOT NULL,
    lease_until BIGINT NOT NULL
);
```

Run the lock loop with `WithLeaderCallback(...)`, honoring the leader `context.Context` and passing `state.Token` as a monotonic fencing token to downstream conditional writes:

```go
package main

import (
    "context"
    "database/sql"
    "log"
    "os"
    "os/signal"
    "syscall"
    "time"

    "github.com/flowerinthenight/spindle-cb"
    _ "github.com/jackc/pgx/v5/stdlib"
)

func main() {
    db, err := sql.Open("pgx", os.Getenv("POSTGRES_DSN"))
    if err != nil {
        log.Fatal(err)
    }
    defer db.Close()

    quit, cancel := context.WithCancel(context.Background())
    lock, err := spindle.New(
        db, "locktable", "mylock",
        spindle.WithDuration(10), // seconds (minimum 5s)
        spindle.WithEnsureTable(true),
        spindle.WithLeaderCallback(nil,
            func(ctx context.Context, state spindle.LeaderState) {
                if !state.Leader {
                    return // lost leadership
                }

                // Do leader work using ctx; cancelled when leadership is lost.
                // Use state.Token as a monotonic fencing token for downstream writes.
                go func() {
                    ticker := time.NewTicker(time.Second)
                    defer ticker.Stop()
                    for {
                        select {
                        case <-ctx.Done():
                            return
                        case <-ticker.C:
                            // Do leader work here...
                        }
                    }
                }()
            }),
    )
    if err != nil {
        log.Fatal(err)
    }

    done := make(chan error, 1)
    lock.Run(quit, done)

    sigch := make(chan os.Signal, 1)
    signal.Notify(sigch, syscall.SIGINT, syscall.SIGTERM)
    <-sigch
    cancel()
    <-done
}
```

## Testing

### Unit tests (no ClockBound or PostgreSQL required)

Unit tests use an injected test clock (`WithClock`) and an in-memory PostgreSQL-semantics driver covering graceful failover, token supersession, ClockBound `UNKNOWN`/`FREE_RUNNING`/`DISRUPTED` fail-closed handling, stalled RPC rejection, and bounded clock skew:

```sh
# macOS (or Linux with libclockbound installed):
go test -race -v ./...

# Linux without libclockbound installed:
CGO_ENABLED=0 go test -v ./...
```

### PostgreSQL and Aurora DSQL integration tests

Start a local PostgreSQL 16 container and set `POSTGRES_DSN`:

```sh
docker run --rm -d --name spindle-pg \
  -e POSTGRES_PASSWORD=postgres \
  -e POSTGRES_DB=spindle \
  -p 5432:5432 postgres:16

# macOS (or Linux with libclockbound installed):
POSTGRES_DSN="postgres://postgres:postgres@localhost:5432/spindle?sslmode=disable" \
  go test -race -v ./...

# Linux without libclockbound installed:
POSTGRES_DSN="postgres://postgres:postgres@localhost:5432/spindle?sslmode=disable" \
  CGO_ENABLED=0 go test -v ./...
```

**Using Amazon Aurora DSQL:** All SQL statements in `spindle-cb` are single-row and extension-free, and work unmodified against Aurora DSQL. Because Aurora DSQL uses short-lived IAM auth tokens (15-minute token validity, 1-hour max connection lifetime), configure your `*sql.DB` with the AWS Aurora DSQL Go connector (`awslabs/aurora-dsql-connectors/go/pgx`) or a `pgx` `BeforeConnect` token generator and `db.SetConnMaxLifetime(45 * time.Minute)`. For quick CLI testing:

```sh
HOST="<cluster-id>.dsql.<region>.on.aws"
TOKEN=$(aws dsql generate-db-connect-admin-auth-token --region <region> --hostname "$HOST")
POSTGRES_DSN="postgres://admin:$(python3 -c 'import sys,urllib.parse; print(urllib.parse.quote(sys.argv[1], safe=""))' "$TOKEN")@${HOST}:5432/postgres?sslmode=require" \
  go test -race -v -run 'TestPostgres' ./...
```

### TLA+ model checking (TLC)

Verify `UniqueTokens`, `AtMostOneDBLeader`, `ValidDBToken`, `MutualExclusion`, and `MonotonicDBToken` under bounded ClockBound uncertainty (`Epsilon`) and clock-sync faults:

```sh
java -XX:+UseParallelGC -cp tla2tools.jar tlc2.TLC \
  -workers auto -config spindle_tla.cfg spindle_tla.tla
```

### Live AWS / ClockBound 3.0 smoke test

An Amazon Linux 2023 cloud-init [startup script](./startup-aws-asg.sh) is provided for spinning up an EC2 instance or [Auto Scaling Group](https://docs.aws.amazon.com/autoscaling/ec2/userguide/auto-scaling-groups.html) with the ClockBound 3.0 daemon and `libclockbound` built and running.

```sh
# Look up the latest Amazon Linux 2023 x86_64 AMI in your region:
$ AL2023_AMI=$(aws ssm get-parameter \
  --name /aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64 \
  --query 'Parameter.Value' --output text)

# Create a launch template (remove KeyName if using SSM Session Manager instead of SSH):
$ aws ec2 create-launch-template \
  --launch-template-name spindle-lt \
  --version-description version1 \
  --launch-template-data '{
    "UserData":"'"$(base64 -w 0 startup-aws-asg.sh)"'",
    "ImageId":"'"$AL2023_AMI"'",
    "InstanceType":"c6i.large",
    "KeyName":"keyName"
  }'

# Create the ASG; update {target-zone} with actual value:
$ aws autoscaling create-auto-scaling-group \
  --auto-scaling-group-name spindle-asg \
  --launch-template LaunchTemplateName=spindle-lt,Version='1' \
  --min-size 1 \
  --max-size 1 \
  --tags Key=Name,Value=spindle-asg \
  --availability-zones {target-zone}

# On the instance, verify ClockBound 3.0 is active and synced:
$ systemctl status clockbound
$ ls -la /var/run/clockbound/shm1 /dev/vmclock0

# Download the static release binary and run multiple instances of `example`:
$ tar xzf spindle-${VERSION}-x86_64-linux.tar.gz
$ ./example -db postgres://postgres:pass@loc.rds.amazonaws.com:5432/spindle -dbg
```

<p align="left">
  <img src="./assets/spindle-cb.png" title="spindle">
</p>

## License

This library is licensed under the [Apache 2.0 License](./LICENSE).
