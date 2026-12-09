#!/bin/sh
# Installs the issuer CLI into ~/.local/bin. Usage:
#   curl -fsSL https://issuer.mb.mesangebleue.io/install.sh | sh
set -eu
BASE="${ISSUER_URL:-__BASE_URL__}"
DIR="${ISSUER_BIN:-$HOME/.local/bin}"
command -v python3 >/dev/null 2>&1 || { echo "issuer needs python3 (3.9 or later)" >&2; exit 1; }
mkdir -p "$DIR"
tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT
curl -fsSL "$BASE/cli/issuer" -o "$tmp"
python3 -c 'import ast,sys; ast.parse(open(sys.argv[1]).read())' "$tmp"
install -m 755 "$tmp" "$DIR/issuer"
echo "Installed $DIR/issuer"
case ":$PATH:" in
  *":$DIR:"*) ;;
  *) echo "Add $DIR to your PATH, e.g.: echo 'export PATH=\"$DIR:\$PATH\"' >> ~/.zshrc" ;;
esac
cat <<NEXT

Next:
  issuer login            # company sign-in in your browser
  issuer skill-install    # teaches your Claude Code to work with the tracker
  claude mcp add --transport http --scope user issuer $BASE/mcp
  issuer link KEY         # inside a repository: it belongs to project KEY
NEXT
