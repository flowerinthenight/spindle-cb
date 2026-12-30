#!/bin/bash
set -euo pipefail

dnf install -y gcc git

export HOME=/root
export CARGO_HOME=/root/.cargo
export RUSTUP_HOME=/root/.rustup
curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs | sh -s -- -y --profile minimal
export PATH="/root/.cargo/bin:$PATH"

git clone --depth 1 --branch 3.0.0 https://github.com/aws/clock-bound /opt/clock-bound
cd /opt/clock-bound

cargo build --release -p clock-bound --features daemon --bin clockbound --bin cbctl
cargo build --release -p clock-bound-ffi

# Install daemon binaries, FFI library, and systemd service.
install -m 755 target/release/clockbound /usr/bin/clockbound
install -m 755 target/release/cbctl /usr/bin/cbctl
install -m 755 clock-bound/assets/configure_phc /usr/sbin/configure_phc
install -m 644 clock-bound/assets/clockbound.service /usr/lib/systemd/system/clockbound.service
install -m 644 clock-bound-ffi/include/clockbound.h /usr/include/clockbound.h
install -m 644 target/release/libclockbound.a /usr/lib/libclockbound.a
install -m 755 target/release/libclockbound.so /usr/lib/libclockbound.so
ldconfig

mkdir -p /var/log/clockbound /var/run/clockbound
install -m 644 clock-bound/assets/example-config-logging-only.toml /etc/clockbound.toml

# Enable ENA PHC if supported by the instance type.
/usr/sbin/configure_phc || true

# ClockBound 3.0 replaces chronyd/ntpd/systemd-timesyncd directly.
systemctl disable --now chronyd 2>/dev/null || true
systemctl daemon-reload
systemctl enable --now clockbound
systemctl status clockbound --no-pager

METADATA_TOKEN=$(curl -sS -X PUT "http://169.254.169.254/latest/api/token" -H "X-aws-ec2-metadata-token-ttl-seconds: 21600")
INTERNAL_IP=$(curl -sS -H "X-aws-ec2-metadata-token: $METADATA_TOKEN" http://169.254.169.254/latest/meta-data/local-ipv4)
echo "internal-ip: $INTERNAL_IP"
