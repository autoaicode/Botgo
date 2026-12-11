#!/usr/bin/env bash
# Deja Termux listo para arrancar GuraBot al abrir la terminal.
# Lo llama el comando de instalación del README.
set -u

LAUNCHER="$HOME/gurabot.sh"
RC="$HOME/.bashrc"

# 1) Lanzador fuera del repo, para poder clonar el repo si no existe aún.
cat > "$LAUNCHER" <<'LAUNCHER_EOF'
#!/data/data/com.termux/files/usr/bin/bash
# GuraBot: clona o actualiza el bot y lo enciende.
# Lo llama ~/.bashrc al abrir Termux; también se puede ejecutar a mano.
set -u
DIR="$HOME/Botgo"
URL="https://github.com/autoaicode/Botgo.git"
LOCK="${PREFIX:-$HOME}/tmp/gurabot.pid"

if [ -f "$LOCK" ] && kill -0 "$(cat "$LOCK")" 2>/dev/null; then
  echo "🦈 GuraBot ya está encendido en otra sesión."
  exit 0
fi
mkdir -p "$(dirname "$LOCK")" 2>/dev/null
echo $$ > "$LOCK"
trap 'rm -f "$LOCK"' EXIT

if [ ! -d "$DIR/.git" ]; then
  echo "🦈 Descargando GuraBot..."
  git clone "$URL" "$DIR" || { echo "❌ No pude clonar el repo. Revisa tu conexión."; exit 1; }
fi

cd "$DIR" || exit 1
echo "🔄 Buscando la última versión..."
git pull --ff-only --quiet || true

if [ ! -x ./botgo ] || [ main.go -nt ./botgo ]; then
  echo "🔨 Compilando GuraBot..."
  go build -o botgo . || { echo "❌ No pude compilar el bot."; exit 1; }
fi

echo "🦈 Encendiendo GuraBot..."
./botgo
LAUNCHER_EOF
chmod +x "$LAUNCHER"

# 2) .bashrc arranca el lanzador al abrir una terminal de Termux.
if ! grep -qF "gurabot.sh" "$RC" 2>/dev/null; then
  cat >> "$RC" <<'RC_EOF'

# GuraBot: al abrir Termux, actualiza y enciende el bot.
[ -t 1 ] && [ -z "${BOTGO_OFF:-}" ] && [ -x "$HOME/gurabot.sh" ] && bash "$HOME/gurabot.sh"
RC_EOF
fi

echo "✅ Termux listo."
echo "   Cierra esta ventana y ábrela otra vez: el bot se enciende solo."
echo "   Para apagarlo: Ctrl+C."
