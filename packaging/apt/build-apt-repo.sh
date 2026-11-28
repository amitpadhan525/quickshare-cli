#!/usr/bin/env bash
set -euo pipefail

if [[ $# -lt 1 || $# -gt 2 ]]; then
  echo "Usage: $0 <apt-repo-dir> [version]" >&2
  exit 1
fi

REPO_DIR="$(cd "$1" && pwd)"
LATEST_VER="${2:-}"

mkdir -p "$REPO_DIR/pool/main/q/quickshare-cli"
cd "$REPO_DIR"

for ARCH in amd64 arm64; do
  BIN_DIR="dists/stable/main/binary-${ARCH}"
  mkdir -p "$BIN_DIR"
  dpkg-scanpackages --multiversion --arch "$ARCH" pool/ > "${BIN_DIR}/Packages"
  gzip -9c "${BIN_DIR}/Packages" > "${BIN_DIR}/Packages.gz"
done

TMP_CONF="$(mktemp)"
trap 'rm -f "$TMP_CONF"' EXIT

cat > "$TMP_CONF" <<'EOF'
APT::FTPArchive::Release {
  Origin "quickshare-cli";
  Label "quickshare-cli";
  Suite "stable";
  Codename "stable";
  Architectures "amd64 arm64";
  Components "main";
  Description "APT repository for quickshare-cli";
};
EOF

apt-ftparchive -c "$TMP_CONF" release dists/stable > dists/stable/Release

rm -f dists/stable/Release.gpg dists/stable/InRelease
gpg --batch --yes --pinentry-mode loopback -abs -o dists/stable/Release.gpg dists/stable/Release
gpg --batch --yes --pinentry-mode loopback --clearsign -o dists/stable/InRelease dists/stable/Release

gpg --export > quickshare-cli.gpg
gpg --armor --export > quickshare-cli.asc
touch .nojekyll

cat > index.html <<EOF
<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <title>quickshare-cli APT Repository</title>
  <style>
    body { font-family: system-ui, -apple-system, sans-serif; max-width: 760px; margin: 48px auto; padding: 0 20px; line-height: 1.6; color: #1f2937; }
    pre { background: #111827; color: #f9fafb; padding: 14px 16px; border-radius: 8px; overflow-x: auto; }
    code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
  </style>
</head>
<body>
  <h1>quickshare-cli APT Repository</h1>
  <p>Ubuntu / Debian APT repository for <a href="https://github.com/amitpadhan525/quickshare-cli">quickshare-cli</a>${LATEST_VER:+ (latest: <code>${LATEST_VER}</code>)}.</p>
  <h2>Install on Ubuntu / Debian (amd64 &amp; arm64)</h2>
  <pre><code>curl -fsSL https://amitpadhan525.github.io/quickshare-cli/quickshare-cli.gpg | sudo tee /usr/share/keyrings/quickshare-cli.gpg &gt;/dev/null
echo "deb [signed-by=/usr/share/keyrings/quickshare-cli.gpg] https://amitpadhan525.github.io/quickshare-cli stable main" | sudo tee /etc/apt/sources.list.d/quickshare-cli.list
sudo apt update
sudo apt install quickshare-cli</code></pre>
</body>
</html>
EOF

echo "APT repository metadata built in $REPO_DIR"
