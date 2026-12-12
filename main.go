// Bot de WhatsApp en un solo archivo (Go + whatsmeow).
//
// Al arrancar sin sesión pregunta el número por consola y muestra el código de
// vinculación de 8 caracteres. La sesión se guarda en ./sessions/ y en los
// siguientes arranques se reconecta sola desde ahí.
//
// Variables de entorno opcionales:
//
//	PHONE            número con código de país, solo dígitos (evita la pregunta)
//	PREFIX           prefijo(s) de comandos, solo # / ! (por defecto "#/!")
//	DB_PATH          archivo de sesión SQLite (por defecto sessions/botgo.db)
//	OWNER_NUMBER     número del dueño (obligatorio para .update restringido)
//	LOG_LEVEL        DEBUG, INFO, WARN o ERROR (por defecto ERROR)
//	LOG_FILE         archivo del registro (por defecto sessions/botgo.log; "off" lo apaga)
//	WARN_LIMIT       avisos antes de expulsar (por defecto 3)
//	AI_API_KEY       clave de la API de IA (si falta, .ai queda desactivado)
//	AI_BASE_URL      base OpenAI-compatible (por defecto https://api.z.ai/api/paas/v4)
//	AI_MODEL         modelo por defecto (por defecto glm-4.5-air)
//	AI_MODELS        modelos permitidos, separados por coma
//	AUTO_UPDATE      on u off: instala sola la última release (por defecto on)
//	UPDATE_INTERVAL  horas entre comprobaciones de versión (por defecto 6)
//	GITHUB_TOKEN     token de solo lectura si el repositorio es privado
//	CLEAN_INTERVAL   horas entre limpiezas de archivos temporales (por defecto 6)
//	CLEAN_AFTER      horas antes de borrar una descarga temporal (por defecto 3)
//	TOR              auto, on u off: manda descargas y consultas por la red onion (auto = sí en Termux)
//	WEB_PORT         puerto local del panel web (por defecto 8099)
package main

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"math/rand/v2"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	_ "time/tzdata"
	"unicode"

	"github.com/KarpelesLab/gowebp"
	"github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waAICommon"
	"go.mau.fi/whatsmeow/proto/waAICommonDeprecated"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/webp"
	"golang.org/x/term"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"
)

const (
	botName    = "GuraBot"
	botVersion = "1.32.0"
	githubRepo = "autoaicode/Botgo"

	// Actualizaciones: al arrancar se revisa la última release y luego cada
	// UPDATE_INTERVAL horas. Si hay una nueva, se descarga el binario ya
	// compilado (no hace falta Go ni git) y el bot se reinicia solo.
	updateCheckEvery = 6 * time.Hour
	updateFirstCheck = 90 * time.Second

	// Sin cola, sin espera y sin límite de comandos en paralelo: cada mensaje
	// se atiende en su propia goroutine y la respuesta sale de una.

	sessionDir = "sessions"

	welcomeDefault = "🦈 ¡Bienvenido {nombre} a *{grupo}*! aaa~ 🌊"
	maxMediaCache  = 300

	// Descargas: límites para no reventar los datos ni la RAM del teléfono.
	maxAudioSize = 16 << 20
	maxVideoSize = 50 << 20
	maxAudioDur  = 15 * time.Minute
	maxVideoDur  = 15 * time.Minute

	// Prefijos válidos. Solo se aceptan estos caracteres: así un PREFIX mal
	// escrito nunca convierte un texto normal ("mping") en comando.
	defaultPrefixes = "#/!"

	// Caracteres que se descartan alrededor del prefijo y del comando, para
	// aceptar tanto "#ping" como "# ping".
	trimSpaceChars = " \t\r\n\u00a0"
)

// menuBanner es la imagen que acompaña al menú (temática Gawr Gura).
//
//go:embed assets/gura-menu.jpg
var menuBanner []byte

var (
	startTime = time.Now()

	phone    = digitsOnly(os.Getenv("PHONE"))
	owner    = digitsOnly(os.Getenv("OWNER_NUMBER"))
	dbPath   = envOr("DB_PATH", filepath.Join(sessionDir, "botgo.db"))
	logLevel = envOr("LOG_LEVEL", "ERROR")
	// LOG_MESSAGES=off silencia el registro de mensajes y comandos en consola.
	logMessages = !strings.EqualFold(envOr("LOG_MESSAGES", "on"), "off")
	prefixes    = parsePrefixes(envOr("PREFIX", defaultPrefixes))
	warnMax     = envInt("WARN_LIMIT", 3)

	aiKey    = strings.TrimSpace(os.Getenv("AI_API_KEY"))
	aiBase   = strings.TrimRight(envOr("AI_BASE_URL", "https://api.z.ai/api/paas/v4"), "/")
	aiModel  = envOr("AI_MODEL", "glm-4.5-air")
	aiModels = splitList(envOr("AI_MODELS", "glm-4.5-air,glm-4.6"))

	httpClient = &http.Client{Timeout: 20 * time.Second}

	// Solo hace falta si el repositorio es privado: .update no puede bajar la
	// release sin autenticarse. En un repo público se deja vacío.
	githubToken = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))

	// Actualización automática (AUTO_UPDATE=off la desactiva).
	autoUpdate  = !updateOff(envOr("AUTO_UPDATE", "on"))
	updateEvery = time.Duration(envInt("UPDATE_INTERVAL", int(updateCheckEvery.Hours()))) * time.Hour

	// Lookup O(1) de prefijos ASCII (el caso normal) sin recorrer el slice.
	prefixFast [128]bool

	stopping atomic.Bool
)

func init() {
	if updateEvery < time.Hour {
		updateEvery = updateCheckEvery
	}
	for _, p := range prefixes {
		if p < 128 {
			prefixFast[p] = true
		}
	}
}

// quietWaLog tapa los avisos de whatsmeow que no aportan nada. Los "retry
// receipts" de mensajes que ya salieron de la caché (lo normal tras un
// reinicio o una reconexión) no se pueden reenviar, así que solo llenan la
// consola con errores que no se pueden arreglar.
type quietWaLog struct{ waLog.Logger }

func (q quietWaLog) Sub(tag string) waLog.Logger { return quietWaLog{q.Logger.Sub(tag)} }

func (q quietWaLog) Errorf(msg string, args ...any) {
	if strings.Contains(msg, "Failed to handle retry receipt") {
		return
	}
	q.Logger.Errorf(msg, args...)
}

// ─────────────────────────── App y estado ───────────────────────────

type App struct {
	client *whatsmeow.Client
	db     *sql.DB

	cmds   []*command
	byName map[string]*command

	groupMu    sync.RWMutex
	stateCache map[string]*groupState

	infoMu    sync.Mutex
	infoCache map[string]*cachedGroupInfo

	replyMu    sync.RWMutex
	replyCache map[string]map[string]string

	media *mediaCache
}

type groupState struct {
	activo      bool
	antilink    bool
	antilinkK   bool
	welcome     bool
	welcomeText string
	silenced    map[string]bool
}

type cachedGroupInfo struct {
	info *types.GroupInfo
	at   time.Time
}

func main() {
	// Si venimos de un .update, esperamos a que el proceso viejo suelte la BD.
	if os.Getenv("BOTGO_RESTART_DELAY") == "1" {
		time.Sleep(2 * time.Second)
	}

	printBootBanner()
	logInfo("bot", "%s v%s arrancando · %s/%s", botName, botVersion, runtime.GOOS, runtime.GOARCH)

	if runtime.GOOS == "android" {
		fmt.Println("📱 Termux detectado. Para dejarlo encendido: `termux-wake-lock` (y desactiva la optimización de batería para Termux).")
	}
	fmt.Printf("⌨️  Prefijos de comandos: %s · ejemplo: %smenu\n", string(prefixes), string(prefixes[0]))
	if raw := strings.TrimSpace(os.Getenv("PREFIX")); raw != "" && strings.Trim(raw, defaultPrefixes) != "" {
		fmt.Printf("⚠️  PREFIX=%q: solo se aceptan los caracteres %s; el resto se ignora.\n", raw, defaultPrefixes)
	}

	ctx := context.Background()
	logger := quietWaLog{waLog.Stdout("wa", logLevel, true)}

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		fatal("no se pudo crear la carpeta de sesión %q: %v", filepath.Dir(dbPath), err)
	}
	if err := os.MkdirAll(downloadRoot(), 0o700); err != nil {
		fatal("no se pudo crear la carpeta de descargas %q: %v", downloadRoot(), err)
	}
	cleanOldDownloads()

	// Herramientas del sistema (Termux): las que falten se instalan solas de
	// fondo, sin avisar por consola ni por WhatsApp.
	go ensureDeps()

	// Limpieza periódica de descargas viejas y binarios .new de updates fallidos.
	go startJanitor()

	// Errores reales al repositorio (solo si hay GITHUB_TOKEN con escritura).
	go startErrorReporter()

	db, err := sql.Open("sqlite", dsn(dbPath))
	if err != nil {
		fatal("no se pudo abrir la base de datos %s: %v", dbPath, err)
	}
	defer db.Close()

	container := sqlstore.NewWithDB(db, "sqlite3", logger)
	if err := container.Upgrade(ctx); err != nil {
		fatal("no se pudo preparar la base de datos: %v", err)
	}

	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		fatal("no se pudo leer la sesión guardada: %v", err)
	}

	client := whatsmeow.NewClient(device, logger)

	app := &App{
		client:     client,
		db:         db,
		byName:     make(map[string]*command),
		stateCache: make(map[string]*groupState),
		infoCache:  make(map[string]*cachedGroupInfo),
		replyCache: make(map[string]map[string]string),
		media:      newMediaCache(maxMediaCache),
	}
	if err := app.migrate(ctx); err != nil {
		fatal("no se pudo preparar las tablas del bot: %v", err)
	}
	app.initCommands()

	client.AddEventHandler(app.onEvent)

	// Panel web: se abre primero para que Tor pueda publicarlo como servicio
	// onion en cuanto arranque.
	startStatusServer()

	// Red onion: en Termux todo sale por Tor (TOR=off lo evita). Si Tor no
	// arranca, el bot sigue con la conexión normal para no quedarse apagado.
	if torWanted() {
		if err := startTor(); err != nil {
			logWarn("tor", "Sin Tor: %v · el bot sigue con la conexión normal", err)
		} else if err := useTor(client); err != nil {
			logWarn("tor", "No pude usar Tor: %v · el bot sigue con la conexión normal", err)
		} else {
			logInfo("tor", "Todo el tráfico del bot sale por la red onion")
		}
	} else {
		logInfo("tor", "Tor apagado (TOR=off): el bot sale directo")
	}

	if aiKey != "" && !aiModelAllowed() {
		fmt.Printf("⚠️  AI_MODEL=%q no está en AI_MODELS (%s); .ai quedará desactivado.\n", aiModel, strings.Join(aiModels, ", "))
	}

	if client.Store.ID == nil {
		logInfo("wa", "Sin sesión guardada en %s · pidiendo número", dbPath)
		fmt.Println("🔗 No hay sesión guardada en", dbPath)
		number, err := askPhone()
		if err != nil {
			fatal("%v", err)
		}
		fmt.Println("⏳ Conectando con WhatsApp...")
		if err := client.Connect(); err != nil {
			fatal("no se pudo conectar con WhatsApp: %v", err)
		}
		if err := requestPairingCode(ctx, client, number); err != nil {
			fatal("%v", err)
		}
	} else {
		logInfo("wa", "Sesión de %s encontrada · reconectando", client.Store.ID.User)
		fmt.Printf("📱 Sesión encontrada (%s) en %s. Reconectando...\n", client.Store.ID.User, dbPath)
		hud.activate()
		if err := client.Connect(); err != nil {
			// Sin Internet al arrancar: no se cierra; el vigilante reintenta y
			// la consola muestra el modo offline con su animación.
			fmt.Println("📡 Sin Internet o WhatsApp no responde:", err)
			hud.setOffline()
		}
	}
	startNetWatch(app)

	// Actualización automática: revisa la última release de GitHub y, si hay
	// una nueva, instala el binario y se reinicia solo (sin Go ni git).
	startAutoUpdater(app)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	stopping.Store(true)
	client.Disconnect()
	stopStatusServer()
	stopTor()
	logInfo("bot", "Bot detenido")
	hud.shutdown()
	logs.close()
	fmt.Println("\n👋 Bot detenido.")
}

// ─────────────────────────── Base de datos ───────────────────────────

func dsn(path string) string {
	return "file:" + path +
		"?_pragma=foreign_keys(1)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_pragma=busy_timeout(10000)" +
		"&_pragma=cache_size(-16384)"
}

func (app *App) migrate(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS grupos (
			jid TEXT PRIMARY KEY,
			activo INTEGER NOT NULL DEFAULT 1,
			antilink INTEGER NOT NULL DEFAULT 0,
			antilink_kick INTEGER NOT NULL DEFAULT 0,
			welcome INTEGER NOT NULL DEFAULT 0,
			welcome_text TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS silenciados (
			grupo TEXT NOT NULL,
			usuario TEXT NOT NULL,
			PRIMARY KEY (grupo, usuario)
		)`,
		`CREATE TABLE IF NOT EXISTS warns (
			grupo TEXT NOT NULL,
			usuario TEXT NOT NULL,
			total INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (grupo, usuario)
		)`,
		`CREATE TABLE IF NOT EXISTS notas (
			chat TEXT NOT NULL,
			nombre TEXT NOT NULL,
			texto TEXT NOT NULL,
			PRIMARY KEY (chat, nombre)
		)`,
		`CREATE TABLE IF NOT EXISTS afk (
			usuario TEXT PRIMARY KEY,
			motivo TEXT NOT NULL,
			desde INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS respuestas (
			chat TEXT NOT NULL,
			trigger TEXT NOT NULL,
			respuesta TEXT NOT NULL,
			PRIMARY KEY (chat, trigger)
		)`,
		`CREATE TABLE IF NOT EXISTS ai_uso (
			usuario TEXT NOT NULL,
			dia TEXT NOT NULL,
			total INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (usuario, dia)
		)`,
	}
	for _, s := range stmts {
		if _, err := app.db.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func (app *App) getState(chat types.JID) *groupState {
	key := chat.String()
	app.groupMu.RLock()
	st := app.stateCache[key]
	app.groupMu.RUnlock()
	if st != nil {
		return st
	}

	st = &groupState{activo: true, welcomeText: welcomeDefault, silenced: map[string]bool{}}
	var a, al, alk, w int
	var wt string
	err := app.db.QueryRow(
		`SELECT activo, antilink, antilink_kick, welcome, welcome_text FROM grupos WHERE jid = ?`, key,
	).Scan(&a, &al, &alk, &w, &wt)
	switch err {
	case nil:
		st.activo, st.antilink, st.antilinkK, st.welcome = a != 0, al != 0, alk != 0, w != 0
		if wt != "" {
			st.welcomeText = wt
		}
	case sql.ErrNoRows:
	default:
		fmt.Println("⚠️  No se pudo leer la configuración del grupo:", err)
	}

	if rows, err := app.db.Query(`SELECT usuario FROM silenciados WHERE grupo = ?`, key); err == nil {
		for rows.Next() {
			var u string
			if rows.Scan(&u) == nil {
				st.silenced[u] = true
			}
		}
		rows.Close()
	}

	app.groupMu.Lock()
	if cur := app.stateCache[key]; cur != nil {
		st = cur
	} else {
		app.stateCache[key] = st
	}
	app.groupMu.Unlock()
	return st
}

// changeState aplica un cambio a la configuración del grupo y lo persiste.
func (app *App) changeState(chat types.JID, fn func(*groupState)) *groupState {
	old := app.getState(chat)
	next := *old
	next.silenced = make(map[string]bool, len(old.silenced))
	for k, v := range old.silenced {
		next.silenced[k] = v
	}
	fn(&next)

	key := chat.String()
	app.groupMu.Lock()
	app.stateCache[key] = &next
	app.groupMu.Unlock()

	if _, err := app.db.Exec(
		`INSERT INTO grupos (jid, activo, antilink, antilink_kick, welcome, welcome_text)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(jid) DO UPDATE SET
		   activo = excluded.activo,
		   antilink = excluded.antilink,
		   antilink_kick = excluded.antilink_kick,
		   welcome = excluded.welcome,
		   welcome_text = excluded.welcome_text`,
		key, boolInt(next.activo), boolInt(next.antilink), boolInt(next.antilinkK),
		boolInt(next.welcome), next.welcomeText,
	); err != nil {
		fmt.Println("⚠️  No se pudo guardar la configuración del grupo:", err)
	}
	return &next
}

func (app *App) setSilenced(chat types.JID, user string, mute bool) *groupState {
	st := app.changeState(chat, func(s *groupState) {
		if mute {
			s.silenced[user] = true
		} else {
			delete(s.silenced, user)
		}
	})
	if mute {
		app.exec(`INSERT OR IGNORE INTO silenciados (grupo, usuario) VALUES (?, ?)`, chat.String(), user)
	} else {
		app.exec(`DELETE FROM silenciados WHERE grupo = ? AND usuario = ?`, chat.String(), user)
	}
	return st
}

func (app *App) warnAdd(chat types.JID, user string) int {
	total := app.warnGet(chat, user) + 1
	app.exec(`INSERT INTO warns (grupo, usuario, total) VALUES (?, ?, ?)
		ON CONFLICT(grupo, usuario) DO UPDATE SET total = excluded.total`, chat.String(), user, total)
	return total
}

func (app *App) warnGet(chat types.JID, user string) int {
	var total int
	if err := app.db.QueryRow(`SELECT total FROM warns WHERE grupo = ? AND usuario = ?`, chat.String(), user).Scan(&total); err != nil {
		return 0
	}
	return total
}

func (app *App) warnReset(chat types.JID, user string) {
	app.exec(`DELETE FROM warns WHERE grupo = ? AND usuario = ?`, chat.String(), user)
}

func (app *App) warnList(chat types.JID) []string {
	rows, err := app.db.Query(`SELECT usuario, total FROM warns WHERE grupo = ? AND total > 0 ORDER BY total DESC`, chat.String())
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u string
		var t int
		if rows.Scan(&u, &t) == nil {
			out = append(out, fmt.Sprintf("• @%s: %d aviso(s)", u, t))
		}
	}
	return out
}

func (app *App) noteSet(chat types.JID, name, text string) error {
	_, err := app.db.Exec(`INSERT INTO notas (chat, nombre, texto) VALUES (?, ?, ?)
		ON CONFLICT(chat, nombre) DO UPDATE SET texto = excluded.texto`, chat.String(), name, text)
	return err
}

func (app *App) noteGet(chat types.JID, name string) (string, bool) {
	var text string
	if err := app.db.QueryRow(`SELECT texto FROM notas WHERE chat = ? AND nombre = ?`, chat.String(), name).Scan(&text); err != nil {
		return "", false
	}
	return text, true
}

func (app *App) noteList(chat types.JID) []string {
	rows, err := app.db.Query(`SELECT nombre FROM notas WHERE chat = ? ORDER BY nombre`, chat.String())
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			out = append(out, n)
		}
	}
	return out
}

func (app *App) noteDel(chat types.JID, name string) bool {
	res, err := app.db.Exec(`DELETE FROM notas WHERE chat = ? AND nombre = ?`, chat.String(), name)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func (app *App) afkSet(user, motivo string) {
	app.exec(`INSERT INTO afk (usuario, motivo, desde) VALUES (?, ?, ?)
		ON CONFLICT(usuario) DO UPDATE SET motivo = excluded.motivo, desde = excluded.desde`,
		user, motivo, time.Now().Unix())
}

func (app *App) afkGet(user string) (motivo string, since time.Time, ok bool) {
	var ts int64
	if err := app.db.QueryRow(`SELECT motivo, desde FROM afk WHERE usuario = ?`, user).Scan(&motivo, &ts); err != nil {
		return "", time.Time{}, false
	}
	return motivo, time.Unix(ts, 0), true
}

func (app *App) afkDel(user string) {
	app.exec(`DELETE FROM afk WHERE usuario = ?`, user)
}

func (app *App) autoReplySet(chat types.JID, trigger, respuesta string) error {
	_, err := app.db.Exec(`INSERT INTO respuestas (chat, trigger, respuesta) VALUES (?, ?, ?)
		ON CONFLICT(chat, trigger) DO UPDATE SET respuesta = excluded.respuesta`, chat.String(), trigger, respuesta)
	if err == nil {
		app.replyMu.Lock()
		delete(app.replyCache, chat.String())
		app.replyMu.Unlock()
	}
	return err
}

func (app *App) autoReplyDel(chat types.JID, trigger string) bool {
	res, err := app.db.Exec(`DELETE FROM respuestas WHERE chat = ? AND trigger = ?`, chat.String(), trigger)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	app.replyMu.Lock()
	delete(app.replyCache, chat.String())
	app.replyMu.Unlock()
	return n > 0
}

func (app *App) autoReplyFind(chat types.JID, text string) (string, bool) {
	key := chat.String()
	app.replyMu.RLock()
	m := app.replyCache[key]
	app.replyMu.RUnlock()

	if m == nil {
		m = map[string]string{}
		if rows, err := app.db.Query(`SELECT trigger, respuesta FROM respuestas WHERE chat = ?`, key); err == nil {
			for rows.Next() {
				var t, r string
				if rows.Scan(&t, &r) == nil {
					m[t] = r
				}
			}
			rows.Close()
		}
		app.replyMu.Lock()
		app.replyCache[key] = m
		app.replyMu.Unlock()
	}

	r, ok := m[strings.ToLower(strings.TrimSpace(text))]
	return r, ok
}

// aiTake cuenta un uso de .ai y devuelve los usos de hoy.
func (app *App) autoReplies(chat types.JID) []string {
	app.autoReplyFind(chat, "\x00") // fuerza la carga en caché si hace falta
	app.replyMu.RLock()
	defer app.replyMu.RUnlock()
	keys := make([]string, 0, len(app.replyCache[chat.String()]))
	for k := range app.replyCache[chat.String()] {
		keys = append(keys, k)
	}
	return keys
}

func (app *App) aiTake(user string) int {
	day := time.Now().Format("2006-01-02")
	app.exec(`INSERT INTO ai_uso (usuario, dia, total) VALUES (?, ?, 1)
		ON CONFLICT(usuario, dia) DO UPDATE SET total = total + 1`, user, day)
	var total int
	if err := app.db.QueryRow(`SELECT total FROM ai_uso WHERE usuario = ? AND dia = ?`, user, day).Scan(&total); err != nil {
		return 0
	}
	return total
}

func (app *App) exec(query string, args ...any) {
	if _, err := app.db.Exec(query, args...); err != nil {
		fmt.Println("⚠️  Error de base de datos:", err)
	}
}

// ─────────────────────────── Vinculación ───────────────────────────

func askPhone() (string, error) {
	if phone != "" {
		return phone, nil
	}
	if !isTerminal() {
		return "", fmt.Errorf("no hay terminal interactiva: ejecuta con PHONE=5215512345678 y vuelve a intentarlo")
	}

	fmt.Println()
	fmt.Println("Escribe tu número de WhatsApp con código de país (solo dígitos).")
	fmt.Println("Ejemplos: México 5215512345678 · España 34600123456 · Colombia 573001234567")
	fmt.Println()

	reader := bufio.NewReader(os.Stdin)
	for range 3 {
		fmt.Print("📱 Número: ")
		line, err := reader.ReadString('\n')
		if err != nil && line == "" {
			return "", fmt.Errorf("no se pudo leer el número: %v", err)
		}
		number := digitsOnly(line)
		if problem := validatePhone(number); problem != "" {
			fmt.Println("❌", problem)
			continue
		}
		return number, nil
	}
	return "", fmt.Errorf("no se recibió un número válido")
}

func validatePhone(number string) string {
	switch {
	case number == "":
		return "escribe solo números, sin + ni espacios."
	case strings.HasPrefix(number, "0"):
		return "empieza con el código de país, sin el 0 inicial."
	case len(number) < 8 || len(number) > 15:
		return "el número debe tener entre 8 y 15 dígitos contando el código de país."
	}
	return ""
}

func requestPairingCode(ctx context.Context, client *whatsmeow.Client, number string) error {
	time.Sleep(2 * time.Second)

	code, err := client.PairPhone(ctx, number, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
	if err != nil {
		return fmt.Errorf("no se pudo generar el código de vinculación: %w", err)
	}

	fmt.Println()
	fmt.Println("════════════════════════════════════════════")
	fmt.Printf("   🔑 CÓDIGO DE VINCULACIÓN: %s\n", code)
	fmt.Println("════════════════════════════════════════════")
	fmt.Println(" 1. Abre WhatsApp en tu teléfono")
	fmt.Println(" 2. Ajustes → Dispositivos vinculados")
	fmt.Println(" 3. Vincular un dispositivo → Vincular con número")
	fmt.Printf(" 4. Escribe el código: %s\n", strings.ReplaceAll(code, "-", ""))
	fmt.Println("    (caduca en ~160 segundos; si expira, reinicia el bot)")
	fmt.Println("════════════════════════════════════════════")
	fmt.Println()
	return nil
}

// ─────────────────────── Consola animada ───────────────────────

// Códigos ANSI de la consola animada. Solo se usan cuando la salida es una
// terminal de verdad (Termux, PC); con nohup o un servicio queda el log plano.
const (
	clrReset  = "\033[0m"
	clrBold   = "\033[1m"
	clrDim    = "\033[2m"
	clrCyan   = "\033[96m" // cian brillante, el azul de Gura
	clrPink   = "\033[95m" // acento rosa
	clrGreen  = "\033[32m"
	clrYellow = "\033[33m"
	clrRed    = "\033[91m"
)

type hudEntry struct {
	id    string
	at    time.Time
	from  string
	chat  string
	kind  string
	text  string
	cmd   string
	args  string
	until time.Time
}

// consoleHUD pinta la pantalla: animación al conectar, una tarjeta por mensaje
// (se borra sola y pasa al siguiente) y una animación de espera cuando no hay
// nada. Mantiene una cola corta para no perder mensajes en ráfaga.
type consoleHUD struct {
	mu          sync.Mutex
	enabled     bool
	active      bool
	start       time.Time
	connected   bool
	connectedAt time.Time
	frame       int
	msgs        int
	cmds        int
	cur         *hudEntry
	queue       []*hudEntry
	stop        chan struct{}

	// Rendimiento del dispositivo y del proceso, refrescado cada segundo.
	perfAt     time.Time
	cpuPct     float64
	cpuTotal   uint64
	cpuIdle    uint64
	memPct     float64
	memUsed    uint64
	memTotal   uint64
	loadAvg    float64
	heapBytes  uint64
	goroutines int
	hasDevice  bool

	// Sin Internet: se muestra el modo offline con su animación hasta que
	// vuelva la red.
	offline         bool
	offlineNotified bool

	// Animación especial de actualización: barra de progreso y tiburón.
	updating   bool
	updTag     string
	updFrom    string
	updStep    string
	updPct     int
	updStarted time.Time

	// Descargas en curso: cada una con su barra, de 0 % a 100 %.
	dls   []*hudDownload
	dlSeq int
}

// hudDownload es una descarga con su barra de progreso. Al terminar se queda
// unos segundos en ✅ 100 % (o ❌) y después se borra sola.
type hudDownload struct {
	id      int
	label   string
	total   int64
	done    int64
	pct     int
	ok      bool
	failed  bool
	note    string
	started time.Time
	until   time.Time
	shown   int
}

var hud = newConsoleHUD()

func newConsoleHUD() *consoleHUD {
	h := &consoleHUD{start: time.Now(), stop: make(chan struct{})}
	h.enabled = stdoutIsTTY() && !strings.EqualFold(envOr("CONSOLE_ANIM", "on"), "off")
	return h
}

func stdoutIsTTY() bool {
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func (h *consoleHUD) isActive() bool {
	if h == nil || !h.enabled {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.active
}

// activate limpia la consola y arranca el bucle de dibujo. Es idempotente.
func (h *consoleHUD) activate() {
	if h == nil || !h.enabled {
		return
	}
	h.mu.Lock()
	if h.active {
		h.mu.Unlock()
		return
	}
	h.active = true
	h.mu.Unlock()
	fmt.Print("\033[2J\033[H")
	go h.loop()
}

func (h *consoleHUD) loop() {
	t := time.NewTicker(120 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			h.draw()
		case <-h.stop:
			return
		}
	}
}

func (h *consoleHUD) shutdown() {
	if h == nil || !h.enabled {
		return
	}
	h.mu.Lock()
	if !h.active {
		h.mu.Unlock()
		return
	}
	h.active = false
	h.mu.Unlock()
	close(h.stop)
	fmt.Print("\033[J\n")
}

// setOnline marca la conexión: primero el aviso de conectado y luego la espera.
func (h *consoleHUD) setOnline() {
	logInfo("wa", "Conectado a WhatsApp")
	if h == nil || !h.enabled {
		return
	}
	h.activate()
	h.mu.Lock()
	h.connected = true
	h.connectedAt = time.Now()
	h.offline = false
	h.offlineNotified = false
	h.mu.Unlock()
}

// setOffline marca el modo sin Internet. No fuerza la consola si todavía no
// está activa (por ejemplo, durante el código de vinculación).
func (h *consoleHUD) setOffline() {
	if h == nil {
		return
	}
	h.mu.Lock()
	already := h.offlineNotified
	h.offlineNotified = true
	h.offline = true
	h.connected = false
	h.mu.Unlock()
	if !already {
		logWarn("net", "Sin Internet · reconectando cuando vuelva la red")
	}
}

func (h *consoleHUD) logMessage(id, from, chat, kind, text string) {
	if h == nil || !h.enabled {
		return
	}
	e := &hudEntry{id: id, at: time.Now(), from: from, chat: chat, kind: kind, text: text}
	h.mu.Lock()
	h.msgs++
	if h.cur == nil {
		h.cur = e
		h.cur.until = time.Now().Add(4 * time.Second)
	} else {
		h.queue = append(h.queue, e)
		if len(h.queue) > 12 {
			h.queue = h.queue[1:]
		}
	}
	h.mu.Unlock()
}

// logCommand completa la tarjeta del mensaje que ejecutó el comando.
func (h *consoleHUD) logCommand(id, cmd, args string) {
	if h == nil || !h.enabled {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cmds++
	if h.cur != nil && h.cur.id == id {
		h.cur.cmd, h.cur.args = cmd, args
		return
	}
	for _, e := range h.queue {
		if e.id == id {
			e.cmd, e.args = cmd, args
			return
		}
	}
}

// draw compone el fotograma completo y lo escribe de una vez (sin parpadeo).
func (h *consoleHUD) draw() {
	h.mu.Lock()
	if !h.active {
		h.mu.Unlock()
		return
	}
	h.frame++
	frame := h.frame
	now := time.Now()
	if h.cur != nil && now.After(h.cur.until) {
		h.cur = nil
	}
	if h.cur == nil && len(h.queue) > 0 {
		h.cur = h.queue[0]
		h.queue = h.queue[1:]
		ttl := 4 * time.Second
		if len(h.queue) > 3 {
			ttl = 2500 * time.Millisecond
		}
		h.cur.until = now.Add(ttl)
	}
	h.samplePerfLocked(now)
	// Descargas en curso: se borran solas unos segundos después de terminar.
	live := h.dls[:0]
	for _, d := range h.dls {
		if !d.until.IsZero() && now.After(d.until) {
			continue
		}
		live = append(live, d)
	}
	h.dls = live
	dls := make([]hudDownload, len(live))
	for i, d := range live {
		dls[i] = *d
	}
	cur := h.cur
	connected := h.connected
	offline := h.offline
	justConnected := connected && now.Sub(h.connectedAt) < 3*time.Second
	msgs, cmds := h.msgs, h.cmds
	queued := len(h.queue)
	start := h.start
	cpuPct, memPct := h.cpuPct, h.memPct
	memUsed, memTotal := h.memUsed, h.memTotal
	heapBytes, goroutines := h.heapBytes, h.goroutines
	loadAvg, hasDevice := h.loadAvg, h.hasDevice
	updating := h.updating
	updTag, updFrom, updStep := h.updTag, h.updFrom, h.updStep
	updPct := h.updPct
	updFor := now.Sub(h.updStarted)
	h.mu.Unlock()

	width, inner := hudLayout()
	var b strings.Builder
	b.WriteString("\033[H")

	// Barra fija de estado: versión, WhatsApp, Tor, tiempo encendido y
	// actividad. Siempre en la primera línea, para leer el bot de un vistazo.
	if !updating {
		wa := "⚪ WhatsApp"
		switch {
		case offline:
			wa = "📡 sin Internet"
		case connected:
			wa = "🟢 WhatsApp"
		}
		tor := "⭕ apagado"
		switch torSnapshot().state {
		case "starting":
			tor = "⏳ arrancando"
		case "ready":
			tor = "🟢 en línea"
		case "failed":
			tor = "🔴 error"
		}
		hdr := fmt.Sprintf(" 🦈 %s v%s  ·  %s  ·  🧅 Tor %s  ·  ⏱ %s  ·  🐟 %d  ·  🎣 %d",
			botName, botVersion, wa, tor, formatUptime(now.Sub(start)), msgs, cmds)
		b.WriteString(clrDim + hudTrunc(hdr, width-1) + clrReset + "\n")
	}

	// Los mensajes van en su propia tarjeta, sin animación: al terminar se
	// borra y vuelve la pantalla de espera animada.
	if updating {
		// Animación especial de actualización: el tiburón nada hacia la versión
		// nueva mientras la barra avanza con la descarga real.
		title := "⬆️ " + botName + " · actualizando"
		if updTag != "" {
			title += " a " + updTag
		}
		b.WriteString(clrCyan + hudTop(title, width) + clrReset + "\n")
		step := updStep
		if step == "" {
			step = "Preparando la actualización"
		}
		for i, ln := range hudWrap(step, inner-2) {
			prefix := "  " + clrCyan + "│" + clrReset + " "
			if i == 0 {
				b.WriteString(prefix + clrPink + clrBold + hudSpinner(frame) + clrReset + " " + clrPink + clrBold + ln + clrReset + "\n")
			} else {
				b.WriteString(prefix + "  " + clrPink + ln + clrReset + "\n")
			}
		}
		bar := inner - 12
		if bar > 40 {
			bar = 40
		}
		if bar < 12 {
			bar = 12
		}
		for _, ln := range hudWrap("🦈 "+hudUpdateBar(updPct, bar, frame), inner) {
			b.WriteString("  " + clrCyan + "│" + clrReset + " " + ln + "\n")
		}
		wave := inner - 1
		if wave > 60 {
			wave = 60
		}
		if wave > 0 {
			if bubbles := hudBubbles(frame, wave); strings.TrimSpace(bubbles) != "" {
				b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrCyan + bubbles + clrReset + "\n")
			}
			b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrCyan + hudWave(frame, wave) + clrReset + "\n")
		}
		if updFrom != "" && updTag != "" {
			for _, ln := range hudWrap("📦 v"+updFrom+"  →  "+updTag+"  ·  ⏱ "+formatUptime(updFor), inner) {
				b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrDim + ln + clrReset + "\n")
			}
		}
		b.WriteString(clrCyan + hudBottom(width) + clrReset + "\n")
		b.WriteString("\n")
		for _, ln := range hudWrap("🦈 aaa~ · instalando la versión nueva, no cierres la consola 💙", width-2) {
			b.WriteString("  " + clrPink + ln + clrReset + "\n")
		}
	} else if cur != nil {
		title := "🦈 mensaje · " + cur.at.Format("15:04:05")
		if queued > 0 {
			title += fmt.Sprintf(" · %d en cola", queued)
		}
		b.WriteString(clrPink + hudTop(title, width) + clrReset + "\n")
		for _, ln := range hudWrap("🦈 "+cur.from, inner) {
			b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrBold + ln + clrReset + "\n")
		}
		for _, ln := range hudWrap("🌊 "+cur.chat+" · 🏷️ "+cur.kind, inner) {
			b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrDim + ln + clrReset + "\n")
		}
		b.WriteString("  " + clrCyan + "│" + clrReset + "\n")
		for _, ln := range hudWrap(cur.text, inner) {
			b.WriteString("  " + clrCyan + "│" + clrReset + " " + ln + "\n")
		}
		if cur.cmd != "" {
			line := "🎣 comando " + cur.cmd
			if cur.args != "" {
				line += " · args: " + cur.args
			}
			b.WriteString("  " + clrCyan + "│" + clrReset + "\n")
			for _, ln := range hudWrap(line, inner) {
				b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrGreen + clrBold + ln + clrReset + "\n")
			}
		}
		b.WriteString(clrCyan + hudBottom(width) + clrReset + "\n")
		// Rendimiento siempre visible, también mientras se muestran mensajes.
		perf := fmt.Sprintf("⚙️ CPU %.0f%% · RAM %.0f%% · 🧠 %s · %d gorutinas", cpuPct, memPct, hudBytes(heapBytes), goroutines)
		if !hasDevice {
			perf = fmt.Sprintf("🧠 %s · %d gorutinas", hudBytes(heapBytes), goroutines)
		}
		for _, ln := range hudWrap(perf, width-2) {
			b.WriteString("  " + clrDim + ln + clrReset + "\n")
		}
	} else if offline {
		// Animación especial: señal que late, burbujas y el tiburón nadando
		// mientras se espera a que vuelva Internet.
		b.WriteString(clrCyan + hudTop("📡 "+botName+" · sin Internet", width) + clrReset + "\n")
		status := "📡 Sin Internet · reconectando " + hudNetBars(frame)
		for i, ln := range hudWrap(status, inner-2) {
			prefix := "  " + clrCyan + "│" + clrReset + " "
			if i == 0 {
				b.WriteString(prefix + clrPink + clrBold + hudSpinner(frame) + clrReset + " " + clrPink + clrBold + ln + clrReset + "\n")
			} else {
				b.WriteString(prefix + "  " + clrPink + ln + clrReset + "\n")
			}
		}
		wave := inner - 1
		if wave > 60 {
			wave = 60
		}
		if wave > 0 {
			if bubbles := hudBubbles(frame, wave); strings.TrimSpace(bubbles) != "" {
				b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrCyan + bubbles + clrReset + "\n")
			}
			b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrCyan + hudWave(frame, wave) + clrReset + "\n")
		}
		for _, ln := range hudWrap("🔌 Cuando vuelva la red me reconecto solita 💙", inner) {
			b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrDim + ln + clrReset + "\n")
		}
		b.WriteString(clrCyan + hudBottom(width) + clrReset + "\n")
		b.WriteString("\n")
		for _, ln := range hudWrap("🦈 aaa~ · esperando la señal para volver 💙", width-2) {
			b.WriteString("  " + clrPink + ln + clrReset + "\n")
		}
	} else {
		status := "🌊 Sumergiéndome en WhatsApp"
		switch {
		case justConnected:
			status = "💙 ¡Conectado! aaa~"
		case connected:
			status = "🦈 En línea · esperando mensajes"
		}
		status += strings.Repeat("·", frame%4)
		b.WriteString(clrCyan + hudTop("🦈 "+botName+" v"+botVersion, width) + clrReset + "\n")
		for i, ln := range hudWrap(status, inner-2) {
			prefix := "  " + clrCyan + "│" + clrReset + " "
			if i == 0 {
				b.WriteString(prefix + clrPink + clrBold + hudSpinner(frame) + clrReset + " " + clrGreen + clrBold + ln + clrReset + "\n")
			} else {
				b.WriteString(prefix + "  " + clrGreen + ln + clrReset + "\n")
			}
		}
		wave := inner - 1
		if wave > 60 {
			wave = 60
		}
		if wave > 0 {
			b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrCyan + hudWave(frame, wave) + clrReset + "\n")
		}
		if hasDevice {
			perf := fmt.Sprintf("⚙️ CPU %s %3.0f%% · RAM %s %3.0f%% (%s/%s)",
				hudBar(cpuPct, 8), cpuPct, hudBar(memPct, 8), memPct, hudBytes(memUsed), hudBytes(memTotal))
			if loadAvg > 0 {
				perf += fmt.Sprintf(" · carga %.2f", loadAvg)
			}
			for _, ln := range hudWrap(perf, inner) {
				b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrDim + ln + clrReset + "\n")
			}
		}
		for _, ln := range hudWrap(fmt.Sprintf("🧠 %s · ⚙️ %d gorutinas · %d núcleos", hudBytes(heapBytes), goroutines, runtime.NumCPU()), inner) {
			b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrDim + ln + clrReset + "\n")
		}
		for _, ln := range hudWrap(fmt.Sprintf("⏱ %s · 🐟 %d mensajes · 🎣 %d comandos", formatUptime(time.Since(start)), msgs, cmds), inner) {
			b.WriteString("  " + clrCyan + "│" + clrReset + " " + clrDim + ln + clrReset + "\n")
		}
		b.WriteString(clrCyan + hudBottom(width) + clrReset + "\n")
		b.WriteString("\n")
		for _, ln := range hudWrap("🦈 aaa~ · escribe "+string(prefixes[0])+"menu en WhatsApp para ver todos los comandos 💙", width-2) {
			b.WriteString("  " + clrPink + ln + clrReset + "\n")
		}
	}
	if !updating {
		b.WriteString("\n")
		b.WriteString(hudTorPanel(width, inner))
		b.WriteString(hudLogPanel(width, inner))
	}
	if block := hudDownloadsBlock(dls, width, inner); block != "" {
		b.WriteString(block)
	}
	b.WriteString("\033[J")
	fmt.Print(b.String())
}

// hudSection abre una sección compacta con su título, para que el estado, el
// registro y el tráfico queden en bloques separados y ordenados.
func hudSection(title string, width int, color string) string {
	head := "  ├─ " + title + " "
	n := width - 1 - hudCells(head) - 2
	if n < 2 {
		n = 2
	}
	return color + head + strings.Repeat("─", n) + "┤" + clrReset + "\n"
}

// hudTorPanel muestra el estado de Tor y un resumen del tráfico onion: cuántas
// consultas salieron, fallos, bytes y las últimas peticiones con su respuesta.
func hudTorPanel(width, inner int) string {
	st := torSnapshot()
	m := onion.snapshot(2)
	title, color := "🧅 Tor · ⭕ apagado", clrDim
	detail := "TOR=off: el bot sale directo a Internet"
	switch st.state {
	case "starting":
		title, color = "🧅 Tor · ⏳ arrancando", clrYellow
		detail = "Abriendo el túnel en " + torProxyURL()
	case "ready":
		title, color = "🧅 Tor · ✅ en línea", clrGreen
		detail = torProxyURL() + " · "
		switch {
		case st.pid > 0:
			detail += fmt.Sprintf("pid %d · ", st.pid)
		case st.external:
			detail += "Tor externo · "
		}
		detail += "⏱ " + formatUptime(time.Since(st.since)) + " · WhatsApp directo"
	case "failed":
		title, color = "🧅 Tor · ❌ sin conexión", clrRed
		detail = firstText(st.detail, "Tor no arrancó") + " · el bot sale directo"
	}
	var b strings.Builder
	b.WriteString(hudSection(title, width, color))
	for _, ln := range hudWrap(detail, inner) {
		b.WriteString("  " + color + "│" + clrReset + " " + ln + "\n")
	}
	traffic := fmt.Sprintf("⬆️ %d consultas · ❌ %d fallos · 📊 %s · ⏭ %d directas",
		m.reqs, m.fails, hudBytes(uint64(m.bytes)), m.direct)
	for _, ln := range hudWrap(traffic, inner) {
		b.WriteString("  " + color + "│" + clrReset + " " + clrDim + ln + clrReset + "\n")
	}
	for i := len(m.hits) - 1; i >= 0; i-- {
		h := m.hits[i]
		res := fmt.Sprintf("%d", h.status)
		if h.err != "" {
			res = "❌"
		}
		size := "—"
		if h.size > 0 {
			size = hudBytes(uint64(h.size))
		}
		line := fmt.Sprintf("%s %s%s → %s · %d ms · %s", h.method, h.host, clampText(h.path, 40), res, h.took.Milliseconds(), size)
		for _, ln := range hudWrap(line, inner) {
			b.WriteString("  " + color + "│" + clrReset + " " + clrDim + ln + clrReset + "\n")
		}
	}
	return b.String()
}

// hudLogPanel pinta las últimas líneas del registro central, con color por
// nivel y el nombre del archivo, para tener todo en una sola pantalla.
func hudLogPanel(width, inner int) string {
	entries := logs.recent(3)
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(hudSection("🗒 registro · "+firstText(logs.path, "sin archivo"), width, clrCyan))
	for _, e := range entries {
		color := clrDim
		switch e.level {
		case "INFO":
			color = clrGreen
		case "WARN":
			color = clrYellow
		case "ERROR":
			color = clrRed
		}
		line := fmt.Sprintf("%s %s %s: %s", e.at.Format("15:04:05"), e.level, e.scope, e.msg)
		for i, ln := range hudWrap(line, inner) {
			prefix := "  " + clrCyan + "│" + clrReset + " "
			if i == 0 {
				b.WriteString(prefix + color + "▸ " + clrReset + ln + "\n")
			} else {
				b.WriteString(prefix + "  " + ln + "\n")
			}
		}
	}
	return b.String()
}

// hudLayout mide la terminal en cada fotograma para que el marco se adapte al
// ancho de la pantalla (Termux, PC y ventanas redimensionadas).
func hudLayout() (width, inner int) {
	w := 0
	if fw, _, err := term.GetSize(int(os.Stdout.Fd())); err == nil && fw > 0 {
		w = fw
	} else if s := strings.TrimSpace(os.Getenv("COLUMNS")); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			w = n
		}
	}
	if w <= 0 {
		w = 80
	}
	if w < 34 {
		w = 34
	}
	if w > 96 {
		w = 96
	}
	return w, w - 5
}

// hudRuneCells cuenta las columnas de un carácter: emoji y símbolos anchos
// ocupan dos; los selectores de variación y el ZWJ, ninguna.
func hudRuneCells(r rune) int {
	switch {
	case r == 0xFE0F || r == 0x200D:
		return 0
	case r >= 0x1F000 || (r >= 0x2600 && r <= 0x27BF) || (r >= 0x2B00 && r <= 0x2BFF):
		return 2
	}
	return 1
}

// hudCells mide el texto visible e ignora los códigos ANSI de color, para que
// las barras y acentos no descuadren el marco.
func hudCells(s string) int {
	n := 0
	esc := false
	for _, r := range s {
		if esc {
			// Secuencia CSI: ESC "[" parámetros y un byte final (la letra del
			// color). El "[" no puede cerrar la secuencia o se contarían los
			// números del color como si fueran texto.
			switch {
			case r == '[':
			case r >= 0x30 && r <= 0x3F:
			case r >= 0x40 && r <= 0x7E:
				esc = false
			}
			continue
		}
		if r == '\x1b' {
			esc = true
			continue
		}
		n += hudRuneCells(r)
	}
	return n
}

// hudTop dibuja el borde superior con la ola a la izquierda y el tiburón a la
// derecha; el título se recorta si no cabe para que nunca rompa el marco.
func hudTop(label string, width int) string {
	head := "  🌊╭─ "
	tail := "─🦈"
	maxLabel := width - 1 - hudCells(head) - hudCells(tail) - 2
	if maxLabel < 1 {
		maxLabel = 1
	}
	head += hudTrunc(label, maxLabel) + " "
	n := width - 1 - hudCells(head) - hudCells(tail)
	if n < 2 {
		n = 2
	}
	return head + strings.Repeat("─", n) + tail
}

func hudBottom(width int) string {
	tail := "🌊"
	n := width - 1 - hudCells("  ╰") - hudCells(tail)
	if n < 2 {
		n = 2
	}
	return "  ╰" + strings.Repeat("─", n) + tail
}

// hudTrunc recorta un texto por celdas de terminal, sin partir emoji.
func hudTrunc(s string, max int) string {
	if max < 1 {
		return ""
	}
	if hudCells(s) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	var out []rune
	w := 0
	for _, r := range s {
		rw := hudRuneCells(r)
		if w+rw > max-1 {
			break
		}
		out = append(out, r)
		w += rw
	}
	return string(out) + "…"
}

// samplePerfLocked refresca una vez por segundo el uso de CPU y RAM del
// dispositivo (desde /proc en Linux y Termux) y la memoria del proceso. Se
// llama con h.mu tomado.
func (h *consoleHUD) samplePerfLocked(now time.Time) {
	if !h.perfAt.IsZero() && now.Sub(h.perfAt) < time.Second {
		return
	}
	h.perfAt = now
	h.goroutines = runtime.NumGoroutine()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	h.heapBytes = ms.HeapAlloc

	if total, idle, ok := readCPUTimes(); ok {
		if h.cpuTotal > 0 && total > h.cpuTotal {
			dt := float64(total - h.cpuTotal)
			di := float64(idle - h.cpuIdle)
			if dt > 0 {
				h.cpuPct = (dt - di) / dt * 100
				h.hasDevice = true
			}
		}
		h.cpuTotal, h.cpuIdle = total, idle
	}
	if used, total, ok := readMemInfo(); ok {
		h.memUsed, h.memTotal = used, total
		h.memPct = float64(used) / float64(total) * 100
		h.hasDevice = true
	}
	if load, ok := readLoadAvg(); ok {
		h.loadAvg = load
	}
}

// readCPUTimes lee los tiempos acumulados de /proc/stat (total e idle).
func readCPUTimes() (total, idle uint64, ok bool) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	line, _, _ := strings.Cut(string(data), "\n")
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, false
	}
	for i := 1; i < len(fields); i++ {
		v, err := strconv.ParseUint(fields[i], 10, 64)
		if err != nil {
			return 0, 0, false
		}
		total += v
		if i == 4 || i == 5 { // idle + iowait
			idle += v
		}
	}
	return total, idle, total > 0
}

// readMemInfo devuelve la RAM usada y total del dispositivo desde /proc/meminfo.
func readMemInfo() (used, total uint64, ok bool) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	var totalKB, availKB uint64
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			totalKB, _ = strconv.ParseUint(fields[1], 10, 64)
		case "MemAvailable:":
			availKB, _ = strconv.ParseUint(fields[1], 10, 64)
		}
	}
	if totalKB == 0 {
		return 0, 0, false
	}
	if availKB > totalKB {
		availKB = totalKB
	}
	return (totalKB - availKB) * 1024, totalKB * 1024, true
}

func readLoadAvg() (float64, bool) {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	return v, err == nil
}

// hudBar dibuja una barra de progreso de n celdas para un porcentaje.
// hudBar pinta la barra con el color de Gura: verde tranquilo, amarillo cuando
// sube y rojo si el dispositivo va ahogado.
func hudBar(pct float64, n int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := int(math.Round(pct / 100 * float64(n)))
	if filled > n {
		filled = n
	}
	color := clrGreen
	switch {
	case pct >= 85:
		color = clrRed
	case pct >= 60:
		color = clrYellow
	}
	return color + strings.Repeat("█", filled) + clrDim + strings.Repeat("░", n-filled) + clrReset
}

// printBootBanner pinta el cartel de arranque con la paleta de Gura.
func printBootBanner() {
	lines := []string{
		"   🦈🌊━━━━━━━━━━━━━━━━━━━━━🌊🦈",
		"       ｡ﾟ•┈୨ 🦈 G U R A   B O T 🦈 ୧┈•ﾟ｡",
		"             aaa~ 💙  v" + botVersion,
		"   🦈🌊━━━━━━━━━━━━━━━━━━━━━🌊🦈",
	}
	if !stdoutIsTTY() {
		for _, ln := range lines {
			fmt.Println(ln)
		}
		return
	}
	fmt.Println(clrCyan + lines[0] + clrReset)
	fmt.Println(clrPink + lines[1] + clrReset)
	fmt.Println(clrCyan + lines[2] + clrReset)
	fmt.Println(clrCyan + lines[3] + clrReset)
}

func hudBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTP"[exp])
}

var hudSpinFrames = []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")

func hudSpinner(frame int) string {
	return string(hudSpinFrames[frame%len(hudSpinFrames)])
}

// updateStart enciende la animación especial de actualización en la consola.
// Sin animación (consola redirigida) deja una línea de texto y el porcentaje.
func (h *consoleHUD) updateStart(tag, from, step string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.updating = true
	h.updTag, h.updFrom, h.updStep = tag, from, step
	h.updPct = -1
	h.updStarted = time.Now()
	enabled := h.enabled
	h.mu.Unlock()
	if enabled {
		h.activate()
		return
	}
	fmt.Printf("⬆️  Actualizando de v%s a %s...\n", from, firstText(tag, "la última versión"))
}

// updateStep cambia el texto del paso actual de la actualización.
func (h *consoleHUD) updateStep(step string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.updStep = step
	enabled := h.enabled
	h.mu.Unlock()
	if !enabled {
		fmt.Println("   " + step)
	}
}

// updatePercent mueve la barra con el porcentaje real de la descarga. Con la
// consola sin animación imprime el avance en la misma línea.
func (h *consoleHUD) updatePercent(pct int) {
	if h == nil {
		return
	}
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	h.mu.Lock()
	changed := pct/10 != h.updPct/10
	h.updPct = pct
	tag, enabled := h.updTag, h.enabled
	h.mu.Unlock()
	if !enabled && changed {
		fmt.Printf("\r   📥 Descargando %s: %d%%", firstText(tag, "el binario"), pct)
		if pct >= 100 {
			fmt.Println()
		}
	}
}

// updateDone apaga la animación y deja la consola como estaba.
func (h *consoleHUD) updateDone() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.updating = false
	h.updPct = -1
	h.mu.Unlock()
}

// ── Descargas en la consola: una barra por descarga ──

var (
	hudPlainMu    sync.Mutex
	hudPlainOwner int // descarga que edita su barra con \r sin animación
)

// dlStart registra una descarga y devuelve su número, para mover su barra.
// Con la animación activa la barra se pinta dentro del marco; sin animación se
// escribe en la consola con una línea que se edita en el sitio.
func (h *consoleHUD) dlStart(label string) int {
	if h == nil {
		return 0
	}
	label = firstText(clampText(strings.TrimSpace(label), 70), "archivo")
	d := &hudDownload{label: label, total: -1, started: time.Now(), shown: -1}
	h.mu.Lock()
	h.dlSeq++
	d.id = h.dlSeq
	h.dls = append(h.dls, d)
	id := d.id
	h.mu.Unlock()
	if h.isActive() {
		return id
	}
	hudPlainMu.Lock()
	if hudPlainOwner != 0 {
		// La barra anterior deja su última línea y la nueva usa la suya.
		fmt.Print("\n")
	}
	hudPlainOwner = id
	fmt.Printf("📥 Empezando descarga: %s\n", label)
	hudPlainMu.Unlock()
	return id
}

// dlAdd suma bytes descargados y mueve la barra de esa descarga en tiempo real.
func (h *consoleHUD) dlAdd(id int, done, total int64) {
	if h == nil {
		return
	}
	h.mu.Lock()
	d := h.dlFindLocked(id)
	if d == nil {
		h.mu.Unlock()
		return
	}
	if total > 0 {
		d.total = total
	}
	d.done = done
	if d.total > 0 {
		d.pct = int(done * 100 / d.total)
		if d.pct > 100 {
			d.pct = 100
		}
	}
	label, pct, full, total := d.label, d.pct, d.done, d.total
	started, shown := d.started, d.shown
	changed := pct/10 != shown/10
	d.shown = pct
	h.mu.Unlock()
	if h.isActive() {
		return
	}
	hudPlainMu.Lock()
	defer hudPlainMu.Unlock()
	line := hudPlainDownload(label, pct, full, total, started, false, "")
	if hudPlainOwner == id {
		fmt.Printf("\r   %s", line)
		return
	}
	if changed {
		fmt.Printf("   %s\n", line)
	}
}

// dlEnd cierra la barra: 100 % si el archivo ya está, o ❌ si falló.
func (h *consoleHUD) dlEnd(id int, ok bool, note string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	d := h.dlFindLocked(id)
	if d == nil {
		h.mu.Unlock()
		return
	}
	if ok {
		d.pct = 100
		if d.total > 0 {
			d.done = d.total
		}
	}
	d.ok, d.failed = ok, !ok
	d.note = note
	d.until = time.Now().Add(4 * time.Second)
	label, pct, full, total := d.label, d.pct, d.done, d.total
	started := d.started
	h.mu.Unlock()
	if h.isActive() {
		return
	}
	hudPlainMu.Lock()
	defer hudPlainMu.Unlock()
	line := hudPlainDownload(label, pct, full, total, started, ok, note)
	if hudPlainOwner == id {
		fmt.Printf("\r   %s\n", line)
		hudPlainOwner = 0
		return
	}
	fmt.Printf("   %s\n", line)
}

func (h *consoleHUD) dlFindLocked(id int) *hudDownload {
	for _, d := range h.dls {
		if d.id == id {
			return d
		}
	}
	return nil
}

// hudPlainDownload arma una línea de descarga para consolas sin animación.
func hudPlainDownload(label string, pct int, done, total int64, started time.Time, ok bool, note string) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	const ancho = 12
	filled := int(math.Round(float64(pct) / 100 * ancho))
	if filled > ancho {
		filled = ancho
	}
	line := clampText(label, 40) + " · [" + strings.Repeat("█", filled) + strings.Repeat("░", ancho-filled) +
		fmt.Sprintf("] %3d%%", pct)
	if total > 0 {
		line += " · " + hudBytes(uint64(done)) + "/" + hudBytes(uint64(total))
	} else if done > 0 {
		line += " · " + hudBytes(uint64(done))
	}
	if s := time.Since(started).Seconds(); s > 0.5 && done > 0 {
		line += " · " + hudBytes(uint64(float64(done)/s)) + "/s"
	}
	switch {
	case ok:
		line += " ✅"
	case note != "":
		line += " ❌ " + clampText(note, 60)
	}
	return line
}

// hudDownloadsBlock pinta en el marco las descargas en curso con su barra.
func hudDownloadsBlock(dls []hudDownload, width, inner int) string {
	if len(dls) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n" + clrCyan + hudTop(fmt.Sprintf("📥 descargas en curso (%d)", len(dls)), width) + clrReset + "\n")
	for _, d := range dls {
		titulo := "📥 Empezando descarga · " + d.label
		switch {
		case d.failed:
			titulo = "❌ " + d.label
			if d.note != "" {
				titulo += " · " + clampText(d.note, 50)
			}
		case d.ok:
			titulo = "✅ " + d.label + " · 100 %"
		}
		for _, ln := range hudWrap(titulo, inner) {
			b.WriteString("  " + clrCyan + "│" + clrReset + " " + ln + "\n")
		}
		line := fmt.Sprintf("[%s] %3d%%", hudBar(float64(d.pct), 12), d.pct)
		if d.total > 0 {
			line += " · " + hudBytes(uint64(d.done)) + "/" + hudBytes(uint64(d.total))
		} else if d.done > 0 {
			line += " · " + hudBytes(uint64(d.done))
		}
		if s := time.Since(d.started).Seconds(); s > 0.5 && d.done > 0 && !d.ok && !d.failed {
			line += " · " + hudBytes(uint64(float64(d.done)/s)) + "/s"
		}
		for _, ln := range hudWrap(line, inner) {
			b.WriteString("  " + clrCyan + "│" + clrReset + " " + ln + "\n")
		}
	}
	b.WriteString(clrCyan + hudBottom(width) + clrReset + "\n")
	return b.String()
}

// hudUpdateBar pinta la barra de la actualización con el tiburón nadando: si el
// porcentaje se conoce la barra avanza; si no, una ola recorre el agua.
func hudUpdateBar(pct, n, frame int) string {
	if n < 8 {
		n = 8
	}
	if pct > 100 {
		pct = 100
	}
	if pct < 0 {
		// Sin tamaño total: una ola recorre el agua mientras se descarga.
		cells := []rune(strings.Repeat("░", n))
		cells[frame%n] = '≈'
		return "[" + clrDim + string(cells) + clrReset + "] " + clrPink + "···" + clrReset
	}
	filled := int(math.Round(float64(pct) / 100 * float64(n)))
	if filled > n {
		filled = n
	}
	// Chispa que corre por la parte llena, como burbujas del tiburón.
	spark := -1
	if filled > 0 {
		spark = (frame / 2) % filled
	}
	body := clrPink + strings.Repeat("█", filled) + clrReset
	if spark >= 0 {
		body = clrPink + strings.Repeat("█", spark) + clrCyan + "▓" + clrReset +
			clrPink + strings.Repeat("█", filled-spark-1) + clrReset
	}
	return "[" + body + clrDim + strings.Repeat("░", n-filled) + clrReset + "] " +
		clrPink + clrBold + fmt.Sprintf("%3d%%", pct) + clrReset
}

// hudWave dibuja una ola que se desplaza y un tiburón que la surca de lado a
// lado, el detalle marinero de la consola.
// hudNetBars dibuja la señal que sube y baja mientras se reconecta.
func hudNetBars(frame int) string {
	frames := []string{"▁", "▂▄", "▃▅▇", "▄▆█", "▅▇█", "▆█", "▇█", "█", "▇█", "▆█", "▅▇█", "▄▆█", "▃▅▇", "▂▄"}
	return frames[frame%len(frames)]
}

// hudBubbles hace flotar burbujas sobre la ola del modo sin Internet.
func hudBubbles(frame, n int) string {
	if n < 4 {
		return ""
	}
	cells := make([]string, n)
	for i := range cells {
		cells[i] = " "
	}
	for k := 0; k < 3; k++ {
		p := (frame/2 + k*n/3) % n
		if p+1 < n {
			cells[p] = "🫧"
			cells[p+1] = ""
		}
	}
	return strings.Join(cells, "")
}

func hudWave(frame, n int) string {
	pat := []rune("▁▂▃▄▅▆▇█▇▆▅▄▃▂▁")
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = string(pat[(frame+i)%len(pat)])
	}
	if n >= 4 {
		span := n - 2
		p := (frame / 2) % (2 * span)
		if p >= span {
			p = 2*span - 1 - p
		}
		out[p] = "🦈"
		out[p+1] = ""
	}
	return strings.Join(out, "")
}

// hudWrap parte el texto en líneas de ancho fijo sin cortar palabras si se
// puede; las palabras gigantes se trocean para no romper el marco.
func hudWrap(s string, width int) []string {
	if width < 2 {
		width = 2
	}
	var out []string
	var line []rune
	lineW := 0
	flush := func() {
		if len(line) > 0 {
			out = append(out, string(line))
			line = nil
			lineW = 0
		}
	}
	for _, word := range strings.Fields(s) {
		wordW := hudCells(word)
		if lineW > 0 && lineW+1+wordW > width {
			flush()
		}
		if wordW > width {
			for _, r := range word {
				rw := hudRuneCells(r)
				if lineW+rw > width && lineW > 0 {
					flush()
				}
				line = append(line, r)
				lineW += rw
				if lineW >= width {
					flush()
				}
			}
			continue
		}
		if lineW > 0 {
			line = append(line, ' ')
			lineW++
		}
		line = append(line, []rune(word)...)
		lineW += wordW
	}
	flush()
	if len(out) == 0 {
		out = append(out, "—")
	}
	return out
}

// ─────────────────────────── Eventos ───────────────────────────

func (app *App) onEvent(evt any) {
	switch v := evt.(type) {
	case *events.Connected:
		hud.setOnline()

	case *events.Message:
		if m := v.Message; m != nil {
			if m.GetImageMessage() != nil || m.GetVideoMessage() != nil || m.GetStickerMessage() != nil {
				app.media.put(v.Info.ID, m)
			}
		}
		if logMessages && !v.Info.IsFromMe {
			logIncoming(v.Info, v.Message)
		}
		// Sin cola ni workers: cada mensaje sale ya en su propia goroutine, así
		// el bot contesta de una aunque lleguen muchos a la vez.
		go app.handleAsync(v)

	case *events.GroupInfo:
		// Si acaban de meter el bot en el grupo, se activa ahí: así responde
		// desde el primer mensaje aunque antes estuviera desactivado.
		if app.botJoined(v) {
			app.changeState(v.JID, func(s *groupState) { s.activo = true })
		}
		if len(v.Join) > 0 {
			go app.welcomeJoin(v)
		}

	case *events.KeepAliveTimeout:
		hud.setOffline()

	case *events.KeepAliveRestored:
		// Los pings volvieron a funcionar: la consola vuelve a estar en línea
		// sin esperar al evento Connected.
		hud.setOnline()

	case *events.Disconnected:
		hud.setOffline()

	case *events.LoggedOut:
		fmt.Printf("⚠️  Sesión cerrada desde el teléfono. Borra %s y vuelve a vincular.\n", dbPath)
	}
}

// handleAsync atiende un mensaje en su propia goroutine: sin cola, sin workers
// y sin espera. El recover evita que un comando roto se lleve el bot.
func (app *App) handleAsync(evt *events.Message) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Println("⚠️  Error procesando un mensaje:", r)
			reportError("mensaje", fmt.Errorf("panic: %v\n%s", r, debug.Stack()))
		}
	}()
	app.handleMessage(evt)
}

// startNetWatch es el parche para cuando el celular se queda sin Internet:
// marca el modo offline en la consola y reintenta conectar cada 8 segundos
// hasta que vuelva la red.
func startNetWatch(app *App) {
	go func() {
		for {
			time.Sleep(8 * time.Second)
			if stopping.Load() || app.client == nil || !app.client.IsLoggedIn() {
				continue
			}
			if app.client.IsConnected() {
				continue
			}
			hud.setOffline()
			_ = app.client.Connect()
		}
	}()
}

// ─────────────────────────── Detección de Termux ───────────────────────────

// isTermux detecta Termux por sus variables y por el binario android. Solo se
// usa para los avisos de la consola y para cerrar la app: la velocidad de
// respuesta ya no depende de la carga del teléfono.
func isTermux() bool {
	return runtime.GOOS == "android" ||
		os.Getenv("TERMUX_VERSION") != "" ||
		strings.Contains(os.Getenv("PREFIX"), "com.termux")
}

func (app *App) handleMessage(evt *events.Message) {
	info := evt.Info
	if info.IsFromMe || evt.Message == nil {
		return
	}
	chat := info.Chat
	// Canales, difusiones y estados no admiten respuestas: se ignoran sin
	// llenar el log con "no se pudo enviar respuesta".
	if !repliableChat(chat) {
		return
	}

	text := messageText(evt.Message)
	c := &msgCtx{
		app:     app,
		client:  app.client,
		evt:     evt,
		info:    info,
		chat:    chat,
		sender:  info.Sender.ToNonAD(),
		chatKey: chat.String(),
		userKey: digitsOnly(info.Sender.ToNonAD().User),
		text:    text,
	}
	c.reply = c.sendText

	isGroup := chat.Server == types.GroupServer || strings.HasSuffix(chat.String(), "@g.us")
	if isGroup {
		c.state = app.getState(chat)
	}

	// AFK: quitarlo al escribir y avisar de los mencionados.
	app.afkCheck(c)

	// Enlaces no permitidos (solo grupos, solo si está activado).
	if isGroup && c.state.antilink && hasLink(text) && !app.isAdmin(c) {
		app.antilinkAction(c)
		return
	}

	// Solo son comandos los mensajes que empiezan con un prefijo válido
	// (#, / o !). Cualquier otro texto se trata como conversación.
	runes := []rune(strings.TrimLeft(text, trimSpaceChars))
	if len(runes) == 0 || (!isPrefix(runes[0]) && !app.legacyDot(runes)) {
		if r, ok := app.autoReplyFind(chat, text); ok && strings.TrimSpace(text) != "" {
			c.reply(r)
		}
		return
	}

	// El prefijo puede venir separado del comando: "# ping" es igual que "#ping".
	rest := strings.TrimLeft(string(runes[1:]), trimSpaceChars)
	cmdName, args := rest, ""
	if i := strings.IndexAny(rest, trimSpaceChars); i >= 0 {
		cmdName, args = rest[:i], strings.TrimSpace(rest[i+1:])
	}
	c.cmd = strings.ToLower(cmdName)
	c.args = strings.TrimSpace(args)
	if c.cmd == "" || strings.ContainsAny(c.cmd, "\n\t") {
		return
	}
	if logMessages {
		logCommand(c)
	}

	if isGroup {
		if !c.state.activo && c.cmd != "on" && c.cmd != "off" {
			if strings.EqualFold(logLevel, "DEBUG") {
				fmt.Printf("🔕 %s: grupo desactivado, se ignoró \"%s\"\n", chat, c.cmd)
			}
			return
		}
		if c.state.silenced[c.userKey] && c.cmd != "unmute" {
			if strings.EqualFold(logLevel, "DEBUG") {
				fmt.Printf("🔇 %s: %s está silenciado, se ignoró \"%s\"\n", chat, c.userKey, c.cmd)
			}
			return
		}
	}

	cmd := app.byName[c.cmd]
	if cmd == nil {
		c.reply(fmt.Sprintf("❓ Comando desconocido: *%s*\nEscribe %smenu para ver los comandos.", c.cmd, string(prefixes[0])))
		return
	}

	if cmd.groupOnly && !isGroup {
		c.reply("👥 Ese comando solo funciona en grupos.")
		return
	}
	if cmd.adminOnly && !app.isAdmin(c) {
		c.reply("⛔ Solo los administradores del grupo pueden usar ese comando.")
		return
	}
	if cmd.ownerOnly && owner != "" && !isOwnerJID(c.sender) {
		c.reply("⛔ Solo el dueño del bot puede usar ese comando.")
		return
	}

	cmd.run(c)
}

func (app *App) welcomeJoin(v *events.GroupInfo) {
	st := app.getState(v.JID)
	if !st.welcome {
		return
	}
	time.Sleep(time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	name := "el grupo"
	if gi, err := app.groupInfo(v.JID, false); err == nil && gi.GroupName.Name != "" {
		name = gi.GroupName.Name
	}

	for _, j := range v.Join {
		if app.client.Store.ID != nil && sameUser(j, app.client.Store.ID.ToNonAD()) {
			continue
		}
		text := strings.ReplaceAll(st.welcomeText, "{nombre}", "@"+j.User)
		text = strings.ReplaceAll(text, "{grupo}", name)
		msg := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String(text),
			ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{j.String()}},
		}}
		if _, err := app.client.SendMessage(ctx, v.JID, msg); err != nil {
			fmt.Println("⚠️  No se pudo enviar la bienvenida:", err)
			return
		}
	}
}

// ─────────────────────────── Comandos: registro ───────────────────────────

type command struct {
	name      string
	aliases   []string
	usage     string
	desc      string
	cat       string
	ownerOnly bool
	adminOnly bool
	groupOnly bool
	run       func(c *msgCtx)
}

type msgCtx struct {
	app     *App
	client  *whatsmeow.Client
	evt     *events.Message
	info    types.MessageInfo
	chat    types.JID
	sender  types.JID
	chatKey string
	userKey string

	state *groupState
	grp   *types.GroupInfo

	text  string
	cmd   string
	args  string
	reply func(string)

	// mediaOK marca que una descarga ya entregó el archivo: así las reacciones
	// (⏳ mientras baja y 🎧/🎬 o ❌ al final) saben cómo terminar.
	mediaOK bool

	// progressID es el ID del primer mensaje de un comando largo (#update,
	// #stop): el resto del flujo lo edita en vez de mandar mensajes sueltos.
	progressID types.MessageID
}

func (app *App) initCommands() {
	add := func(cmd *command) {
		app.cmds = append(app.cmds, cmd)
		app.byName[cmd.name] = cmd
		for _, a := range cmd.aliases {
			app.byName[a] = cmd
		}
	}

	// General
	add(&command{name: "menu", aliases: []string{"comandos"}, usage: ".menu",
		desc: "Lista de comandos", cat: "General", run: (*msgCtx).cmdMenu})
	add(&command{name: "help", aliases: []string{"ayuda"}, usage: ".help <comando>",
		desc: "Detalle y uso de un comando", cat: "General", run: (*msgCtx).cmdHelp})
	add(&command{name: "ping", aliases: []string{"pong"}, usage: ".ping",
		desc: "Latencia, estado del bot y batería", cat: "General", run: (*msgCtx).cmdPing})
	add(&command{name: "update", aliases: []string{"actualizar"}, usage: ".update",
		desc: "Actualiza el bot a la última versión", cat: "General", ownerOnly: true, run: (*msgCtx).cmdUpdate})
	add(&command{name: "version", aliases: []string{"ver", "acerca", "about"}, usage: ".version",
		desc: "Versión del bot y estado de las actualizaciones", cat: "General", run: (*msgCtx).cmdVersion})
	add(&command{name: "onion", aliases: []string{"panel", "web"}, usage: ".onion",
		desc: "Enlace de la página en vivo por la red Tor", cat: "General", ownerOnly: true, run: (*msgCtx).cmdOnion})
	add(&command{name: "stop", aliases: []string{"apagar", "detener", "salir"}, usage: ".stop",
		desc: "Apaga el bot y cierra Termux (pide confirmación y/n en la consola)", cat: "General", ownerOnly: true, run: (*msgCtx).cmdStop})
	add(&command{name: "rich", aliases: []string{"ricos", "a2ui"}, usage: ".rich <1-13 | nombre>",
		desc: "Manda mensajes especiales de WhatsApp: formatos, botones, listas, carrusel, plantilla, encuesta, evento, AI rich y A2UI", cat: "Utilidades", run: (*msgCtx).cmdRich})
	add(&command{name: "device", aliases: []string{"dispositivo", "origen"}, usage: ".device (responde a un mensaje)",
		desc: "Deduce el dispositivo y el tipo de cifrado del mensaje (o del citado)", cat: "Utilidades", run: (*msgCtx).cmdDevice})

	// Stickers y utilidades
	add(&command{name: "sticker", aliases: []string{"s", "stiker"}, usage: ".sticker (responde a una imagen o video)",
		desc: "Convierte imagen o video en sticker", cat: "Multimedia", run: (*msgCtx).cmdSticker})
	add(&command{name: "toimg", aliases: []string{"toimage", "img", "sticker2img"}, usage: ".toimg (responde a un sticker)",
		desc: "Convierte un sticker en imagen PNG", cat: "Multimedia", run: (*msgCtx).cmdToImg})
	add(&command{name: "audiosticker", aliases: []string{"stikeraudio", "stickeraudio", "figurinhasom", "saudio"}, usage: ".audiosticker",
		desc: "Crea un sticker de 512×512 con audio (máx. 25 s): responde a un audio, con o sin imagen", cat: "Multimedia", run: (*msgCtx).cmdAudioSticker})
	add(&command{name: "setaudiosticker", aliases: []string{"setstikeraudio", "setfigurinhasom"}, usage: ".setaudiosticker <paquete> [autor]",
		desc: "Configura el paquete y el autor del audio sticker", cat: "Multimedia", run: (*msgCtx).cmdSetAudioSticker})
	add(&command{name: "play", aliases: []string{"mp3", "audio", "album", "cancion", "canción", "mp3b", "disco", "song", "yt", "ytmp3"}, usage: ".play <texto o enlace>",
		desc: "Descarga audio MP3 (YouTube/TikTok/Facebook)", cat: "Descargas", run: (*msgCtx).cmdPlay})
	add(&command{name: "video", aliases: []string{"mp4", "dl", "ytmp4", "play2"}, usage: ".video <enlace> [360|480|720]",
		desc: "Descarga video MP4 hasta 720p", cat: "Descargas", run: (*msgCtx).cmdVideo})
	add(&command{name: "tiktok", aliases: []string{"tt"}, usage: ".tiktok <enlace> [360|480|720]",
		desc: "Descarga un video de TikTok", cat: "Descargas", run: (*msgCtx).cmdTikTok})
	add(&command{name: "kwai", aliases: []string{"kuaishou"}, usage: ".kwai <enlace>",
		desc: "Descarga un video de Kwai", cat: "Descargas", run: (*msgCtx).cmdKwai})
	add(&command{name: "pinterest", aliases: []string{"pin"}, usage: ".pinterest <enlace o búsqueda>",
		desc: "Envía imágenes de Pinterest en álbum", cat: "Descargas", run: (*msgCtx).cmdPinterest})
	add(&command{name: "qr", aliases: []string{"codigoqr"}, usage: ".qr <texto o enlace>",
		desc: "Genera un código QR", cat: "Utilidades", run: (*msgCtx).cmdQR})
	add(&command{name: "clima", aliases: []string{"tiempo"}, usage: ".clima <ciudad>",
		desc: "Clima actual de una ciudad", cat: "Utilidades", run: (*msgCtx).cmdClima})
	add(&command{name: "encuesta", aliases: []string{"poll"}, usage: ".encuesta pregunta | opción 1 | opción 2",
		desc: "Crea una encuesta", cat: "Utilidades", run: (*msgCtx).cmdEncuesta})
	add(&command{name: "acortar", aliases: []string{"short"}, usage: ".acortar <enlace>",
		desc: "Acorta un enlace", cat: "Utilidades", run: (*msgCtx).cmdAcortar})
	add(&command{name: "ai", aliases: []string{"ia", "gpt"}, usage: ".ai <pregunta>",
		desc: "Pregunta a la IA", cat: "IA", run: (*msgCtx).cmdAI})

	// Administración de grupos
	add(&command{name: "on", aliases: []string{"activar"}, usage: ".on",
		desc: "Activa el bot en el grupo", cat: "Grupos", groupOnly: true, adminOnly: true, run: (*msgCtx).cmdOn})
	add(&command{name: "off", aliases: []string{"desactivar"}, usage: ".off",
		desc: "Desactiva el bot en el grupo", cat: "Grupos", groupOnly: true, adminOnly: true, run: (*msgCtx).cmdOff})
	add(&command{name: "antilink", aliases: []string{"antienlace"}, usage: ".antilink on | off | kick",
		desc: "Avisa o expulsa por enlaces", cat: "Grupos", groupOnly: true, adminOnly: true, run: (*msgCtx).cmdAntilink})
	add(&command{name: "welcome", aliases: []string{"bienvenida"}, usage: ".welcome on | off | texto <mensaje>",
		desc: "Mensaje de bienvenida", cat: "Grupos", groupOnly: true, adminOnly: true, run: (*msgCtx).cmdWelcome})
	add(&command{name: "warn", aliases: []string{"advertir"}, usage: ".warn @usuario [motivo]",
		desc: "Advierte a un miembro", cat: "Grupos", groupOnly: true, adminOnly: true, run: (*msgCtx).cmdWarn})
	add(&command{name: "warns", aliases: []string{"advertencias"}, usage: ".warns",
		desc: "Lista las advertencias", cat: "Grupos", groupOnly: true, run: (*msgCtx).cmdWarns})
	add(&command{name: "resetwarns", aliases: []string{"resetwarn"}, usage: ".resetwarns @usuario",
		desc: "Borra las advertencias de alguien", cat: "Grupos", groupOnly: true, adminOnly: true, run: (*msgCtx).cmdResetWarns})
	add(&command{name: "kick", aliases: []string{"expulsar", "ban"}, usage: ".kick @usuario",
		desc: "Expulsa a un miembro", cat: "Grupos", groupOnly: true, adminOnly: true, run: (*msgCtx).cmdKick})
	add(&command{name: "mute", aliases: []string{"silenciar"}, usage: ".mute @usuario",
		desc: "El bot ignora a ese usuario", cat: "Grupos", groupOnly: true, adminOnly: true, run: (*msgCtx).cmdMute})
	add(&command{name: "unmute", aliases: []string{"desilenciar"}, usage: ".unmute @usuario",
		desc: "Vuelve a atender a ese usuario", cat: "Grupos", groupOnly: true, adminOnly: true, run: (*msgCtx).cmdUnmute})
	add(&command{name: "tagall", aliases: []string{"todos"}, usage: ".tagall [mensaje]",
		desc: "Menciona a todo el grupo", cat: "Grupos", groupOnly: true, adminOnly: true, run: (*msgCtx).cmdTagall})
	add(&command{name: "hidetag", aliases: []string{"tagoculto"}, usage: ".hidetag [mensaje]",
		desc: "Aviso sin menciones visibles", cat: "Grupos", groupOnly: true, adminOnly: true, run: (*msgCtx).cmdHidetag})
	add(&command{name: "grupo", aliases: []string{"group", "cerrargrupo"}, usage: ".grupo abrir | cerrar | bloquear | desbloquear",
		desc: "Abre o cierra el grupo y bloquea la edición de su información", cat: "Grupos", groupOnly: true, adminOnly: true, run: (*msgCtx).cmdGrupo})

	// Notas
	add(&command{name: "save", aliases: []string{"setnota", "guardar"}, usage: ".save <nombre> <texto>",
		desc: "Guarda una nota en este chat", cat: "Notas", run: (*msgCtx).cmdSave})
	add(&command{name: "nota", aliases: []string{"getnota", "faq"}, usage: ".nota <nombre>",
		desc: "Muestra una nota guardada", cat: "Notas", run: (*msgCtx).cmdNota})
	add(&command{name: "notas", aliases: []string{"faqs"}, usage: ".notas",
		desc: "Lista las notas del chat", cat: "Notas", run: (*msgCtx).cmdNotas})
	add(&command{name: "delnota", aliases: []string{"borrarNota"}, usage: ".delnota <nombre>",
		desc: "Borra una nota", cat: "Notas", run: (*msgCtx).cmdDelNota})

	// Extras
	add(&command{name: "afk", aliases: []string{"ausente"}, usage: ".afk [motivo]",
		desc: "Avisa que estás ausente", cat: "Extras", run: (*msgCtx).cmdAfk})
	add(&command{name: "setreply", aliases: []string{"addreply"}, usage: ".setreply hola => ¡Hola!",
		desc: "Respuesta automática en este chat", cat: "Extras", run: (*msgCtx).cmdSetReply})
	add(&command{name: "delreply", aliases: []string{"delrespuesta"}, usage: ".delreply hola",
		desc: "Borra una respuesta automática", cat: "Extras", run: (*msgCtx).cmdDelReply})
	add(&command{name: "replies", aliases: []string{"respuestas"}, usage: ".replies",
		desc: "Lista las respuestas automáticas", cat: "Extras", run: (*msgCtx).cmdReplies})

	// Descargas con APIs gratuitas (portadas de Bot.python)
	add(&command{name: "instagram", aliases: []string{"insta", "ig"}, usage: ".instagram <enlace>",
		desc: "Descarga foto o video de Instagram", cat: "Descargas", run: (*msgCtx).cmdInstagram})
	add(&command{name: "facebook", aliases: []string{"fb"}, usage: ".facebook <enlace>",
		desc: "Descarga un video de Facebook", cat: "Descargas", run: (*msgCtx).cmdFacebook})
	add(&command{name: "fbstalk", aliases: []string{}, usage: ".fbstalk <enlace>",
		desc: "Info de un video o perfil de Facebook", cat: "Descargas", run: (*msgCtx).cmdFbstalk})
	add(&command{name: "spotify", aliases: []string{}, usage: ".spotify <búsqueda>",
		desc: "Busca canciones en Spotify", cat: "Descargas", run: (*msgCtx).cmdSpotify})
	add(&command{name: "spotifydl", aliases: []string{}, usage: ".spotifydl <enlace>",
		desc: "Descarga una canción de Spotify", cat: "Descargas", run: (*msgCtx).cmdSpotifyDL})
	add(&command{name: "mediafire", aliases: []string{"mf"}, usage: ".mediafire <enlace>",
		desc: "Descarga un archivo de MediaFire", cat: "Descargas", run: (*msgCtx).cmdMediafire})
	add(&command{name: "captura", aliases: []string{"ssweb", "screenshot"}, usage: ".captura <url>",
		desc: "Captura de pantalla de una web", cat: "Descargas", run: (*msgCtx).cmdCaptura})
	add(&command{name: "tourl", aliases: []string{}, usage: ".tourl <url>",
		desc: "Sube un archivo y devuelve enlaces", cat: "Descargas", run: (*msgCtx).cmdToURL})
	add(&command{name: "ytmusic", aliases: []string{}, usage: ".ytmusic <búsqueda>",
		desc: "Busca música en YouTube Music", cat: "Descargas", run: (*msgCtx).cmdYTMusic})
	add(&command{name: "ytsearch", aliases: []string{"yts", "buscarvideo"}, usage: ".ytsearch <búsqueda>",
		desc: "Busca videos en YouTube y da los enlaces", cat: "Descargas", run: (*msgCtx).cmdYTSearch})
	add(&command{name: "shorts", aliases: []string{"ytshorts"}, usage: ".shorts <enlace>",
		desc: "Descarga un YouTube Short en MP4", cat: "Descargas", run: (*msgCtx).cmdShorts})
	add(&command{name: "curl", aliases: []string{"webinfo", "fetch"}, usage: ".curl <url>",
		desc: "Estado, tipo y vista previa de una URL", cat: "Utilidades", run: (*msgCtx).cmdCurl})

	// IA
	add(&command{name: "deepseek", aliases: []string{"ds"}, usage: ".deepseek <pregunta>",
		desc: "Pregunta a la IA DeepSeek", cat: "IA", run: (*msgCtx).cmdDeepSeek})
	add(&command{name: "deepai", aliases: []string{}, usage: ".deepai <pregunta>",
		desc: "Chatea con la IA de DeepAI", cat: "IA", run: (*msgCtx).cmdDeepAI})
	add(&command{name: "humanizar", aliases: []string{}, usage: ".humanizar [estilo] <texto>",
		desc: "Reescribe un texto para que suene humano", cat: "IA", run: (*msgCtx).cmdHumanizar})
	add(&command{name: "tts", aliases: []string{"voz"}, usage: ".tts <texto>",
		desc: "Convierte un texto en voz", cat: "IA", run: (*msgCtx).cmdTTS})
	add(&command{name: "brat", aliases: []string{}, usage: ".brat <texto>",
		desc: "Imagen con el estilo brat", cat: "IA", run: (*msgCtx).cmdBrat})
	add(&command{name: "bratvid", aliases: []string{}, usage: ".bratvid <texto>",
		desc: "Video con el estilo brat", cat: "IA", run: (*msgCtx).cmdBratVid})
	add(&command{name: "banner", aliases: []string{}, usage: ".banner <texto>",
		desc: "Banner de bienvenida con tu texto", cat: "IA", run: (*msgCtx).cmdBanner})
	add(&command{name: "cumple", aliases: []string{}, usage: ".cumple <nombre> <edad> <fecha>",
		desc: "Tarjeta de cumpleaños", cat: "IA", run: (*msgCtx).cmdCumple})
	add(&command{name: "nivel", aliases: []string{}, usage: ".nivel <nombre> <nivel> <xp> <máx>",
		desc: "Tarjeta de nivel", cat: "IA", run: (*msgCtx).cmdNivel})
	add(&command{name: "apistatus", aliases: []string{"api"}, usage: ".apistatus",
		desc: "Consumo de la API de YOSOYYO", cat: "IA", run: (*msgCtx).cmdAPIStatus})

	// Consultas y utilidades
	add(&command{name: "hora", aliases: []string{"time", "reloj", "clock"}, usage: ".hora [país/ciudad]",
		desc: "Tarjeta con la hora, la fecha y la zona (o la hora de otro lugar)", cat: "Utilidades", run: (*msgCtx).cmdHora})
	add(&command{name: "wiki", aliases: []string{"wikipedia"}, usage: ".wiki <tema>",
		desc: "Resumen de Wikipedia", cat: "Utilidades", run: (*msgCtx).cmdWiki})
	add(&command{name: "traducir", aliases: []string{"tr"}, usage: ".traducir <idioma> <texto>",
		desc: "Traduce desde español", cat: "Utilidades", run: (*msgCtx).cmdTraducir})
	add(&command{name: "noticias", aliases: []string{"news"}, usage: ".noticias",
		desc: "Titulares de BBC Mundo y El País", cat: "Utilidades", run: (*msgCtx).cmdNoticias})
	add(&command{name: "publicar", aliases: []string{"telegraph"}, usage: ".publicar [título |] <texto>",
		desc: "Publica un texto largo en telegra.ph", cat: "Utilidades", run: (*msgCtx).cmdPublicar})
	add(&command{name: "claves", aliases: []string{}, usage: ".claves",
		desc: "Estado de las claves de APIs", cat: "Utilidades", run: (*msgCtx).cmdClaves})
	add(&command{name: "buscar", aliases: []string{"find"}, usage: ".buscar <texto>",
		desc: "Encuentra un comando por nombre o tema", cat: "Utilidades", run: (*msgCtx).cmdBuscar})
	add(&command{name: "info", aliases: []string{}, usage: ".info",
		desc: "Tus datos de WhatsApp", cat: "Utilidades", run: (*msgCtx).cmdInfo})
	add(&command{name: "salud", aliases: []string{"health"}, usage: ".salud",
		desc: "Estado del bot y de la API", cat: "Utilidades", run: (*msgCtx).cmdSalud})
	add(&command{name: "dispositivo", aliases: []string{"device", "telefono", "celular"}, usage: ".dispositivo",
		desc: "Datos del teléfono: modelo, RAM, CPU, almacenamiento y batería", cat: "Utilidades", run: (*msgCtx).cmdDispositivo})

	// Datos y consultas rápidas
	add(&command{name: "cripto", aliases: []string{"coin"}, usage: ".cripto <moneda>",
		desc: "Precio de una criptomoneda", cat: "Consultas", run: (*msgCtx).cmdCripto})
	add(&command{name: "divisa", aliases: []string{"cambio"}, usage: ".divisa <cantidad> <de> <a>",
		desc: "Convierte divisas (ej. 100 USD EUR)", cat: "Consultas", run: (*msgCtx).cmdDivisa})
	add(&command{name: "sismos", aliases: []string{"terremotos"}, usage: ".sismos",
		desc: "Últimos sismos de magnitud 2.5+", cat: "Consultas", run: (*msgCtx).cmdSismos})
	add(&command{name: "pokemon", aliases: []string{}, usage: ".pokemon <nombre>",
		desc: "Datos de un Pokémon", cat: "Consultas", run: (*msgCtx).cmdPokemon})
	add(&command{name: "github", aliases: []string{"gh"}, usage: ".github <usuario>",
		desc: "Perfil de GitHub", cat: "Consultas", run: (*msgCtx).cmdGithub})
	add(&command{name: "ip", aliases: []string{}, usage: ".ip <ip o dominio>",
		desc: "Geolocaliza una IP", cat: "Consultas", run: (*msgCtx).cmdIP})
	add(&command{name: "dns", aliases: []string{}, usage: ".dns <dominio> [tipo]",
		desc: "Consulta DNS (A, MX, TXT…)", cat: "Consultas", run: (*msgCtx).cmdDNS})
	add(&command{name: "whois", aliases: []string{}, usage: ".whois <dominio>",
		desc: "Registro y caducidad de un dominio", cat: "Consultas", run: (*msgCtx).cmdWhois})
	add(&command{name: "nasa", aliases: []string{}, usage: ".nasa [tema]",
		desc: "Foto del día o imágenes de la NASA", cat: "Consultas", run: (*msgCtx).cmdNASA})
	add(&command{name: "receta", aliases: []string{"comida"}, usage: ".receta [plato]",
		desc: "Receta con ingredientes e instrucciones", cat: "Consultas", run: (*msgCtx).cmdReceta})
	add(&command{name: "trago", aliases: []string{"cocktail"}, usage: ".trago [nombre]",
		desc: "Cóctel con ingredientes y preparación", cat: "Consultas", run: (*msgCtx).cmdTrago})
	add(&command{name: "serie", aliases: []string{}, usage: ".serie <título>",
		desc: "Busca una serie de televisión", cat: "Consultas", run: (*msgCtx).cmdSerie})
	add(&command{name: "anime", aliases: []string{}, usage: ".anime <título>",
		desc: "Busca un anime", cat: "Consultas", run: (*msgCtx).cmdAnime})
	add(&command{name: "libro", aliases: []string{}, usage: ".libro <título>",
		desc: "Busca un libro en Open Library", cat: "Consultas", run: (*msgCtx).cmdLibro})
	add(&command{name: "aire", aliases: []string{}, usage: ".aire <ciudad>",
		desc: "Calidad del aire de una ciudad", cat: "Consultas", run: (*msgCtx).cmdAire})
	add(&command{name: "pais", aliases: []string{"country"}, usage: ".pais <nombre>",
		desc: "Datos de un país", cat: "Consultas", run: (*msgCtx).cmdPais})
	add(&command{name: "stack", aliases: []string{"so"}, usage: ".stack <búsqueda>",
		desc: "Preguntas de Stack Overflow", cat: "Consultas", run: (*msgCtx).cmdStack})
	add(&command{name: "radio", aliases: []string{}, usage: ".radio <nombre>",
		desc: "Emisoras de radio en línea", cat: "Consultas", run: (*msgCtx).cmdRadio})
	add(&command{name: "mc", aliases: []string{"minecraft"}, usage: ".mc <servidor>",
		desc: "Estado de un servidor de Minecraft", cat: "Consultas", run: (*msgCtx).cmdMC})
	add(&command{name: "carta", aliases: []string{}, usage: ".carta [cantidad]",
		desc: "Saca cartas de la baraja", cat: "Consultas", run: (*msgCtx).cmdCarta})
	add(&command{name: "trivia", aliases: []string{}, usage: ".trivia",
		desc: "Pregunta de trivia con opciones", cat: "Consultas", run: (*msgCtx).cmdTrivia})
	add(&command{name: "wayback", aliases: []string{}, usage: ".wayback <url>",
		desc: "Copia antigua de una página", cat: "Consultas", run: (*msgCtx).cmdWayback})
	add(&command{name: "sol", aliases: []string{}, usage: ".sol <ciudad>",
		desc: "Amanecer y atardecer de una ciudad", cat: "Consultas", run: (*msgCtx).cmdSol})
	add(&command{name: "accion", aliases: []string{"stock"}, usage: ".accion <símbolo>",
		desc: "Precio de una acción o divisa", cat: "Consultas", run: (*msgCtx).cmdAccion})
	add(&command{name: "iss", aliases: []string{}, usage: ".iss",
		desc: "Dónde está la Estación Espacial", cat: "Consultas", run: (*msgCtx).cmdISS})
	add(&command{name: "color", aliases: []string{}, usage: ".color <hex>",
		desc: "Datos de un color (ej. 24b1e0)", cat: "Consultas", run: (*msgCtx).cmdColor})
	add(&command{name: "nombre", aliases: []string{}, usage: ".nombre <nombre>",
		desc: "Edad, género y país probables", cat: "Consultas", run: (*msgCtx).cmdNombre})
	add(&command{name: "feriados", aliases: []string{}, usage: ".feriados <código país> [año]",
		desc: "Feriados oficiales (ej. .feriados CO)", cat: "Consultas", run: (*msgCtx).cmdFeriados})
	add(&command{name: "cerveza", aliases: []string{}, usage: ".cerveza <nombre>",
		desc: "Cervecerías de Open Brewery DB", cat: "Consultas", run: (*msgCtx).cmdCerveza})
	add(&command{name: "producto", aliases: []string{}, usage: ".producto <código de barras>",
		desc: "Info nutricional de un producto", cat: "Consultas", run: (*msgCtx).cmdProducto})
	add(&command{name: "musica", aliases: []string{}, usage: ".musica <artista>",
		desc: "Ficha de un artista en MusicBrainz", cat: "Consultas", run: (*msgCtx).cmdMusica})
	add(&command{name: "letra", aliases: []string{"lyrics", "lyric"}, usage: ".letra <canción o artista>",
		desc: "Letra de una canción", cat: "Consultas", run: (*msgCtx).cmdLetra})
	add(&command{name: "deporte", aliases: []string{}, usage: ".deporte <equipo>",
		desc: "Ficha de un equipo (TheSportsDB)", cat: "Consultas", run: (*msgCtx).cmdDeporte})
	add(&command{name: "covid", aliases: []string{}, usage: ".covid [país]",
		desc: "Datos de COVID-19", cat: "Consultas", run: (*msgCtx).cmdCovid})
	add(&command{name: "app", aliases: []string{}, usage: ".app <búsqueda>",
		desc: "Busca apps en la App Store", cat: "Consultas", run: (*msgCtx).cmdApp})
	add(&command{name: "universidad", aliases: []string{}, usage: ".universidad <país>",
		desc: "Universidades de un país", cat: "Consultas", run: (*msgCtx).cmdUniversidad})
	add(&command{name: "mar", aliases: []string{}, usage: ".mar <ciudad>",
		desc: "Oleaje y periodo de olas", cat: "Consultas", run: (*msgCtx).cmdMar})
	add(&command{name: "f1", aliases: []string{}, usage: ".f1",
		desc: "Resultados de la última carrera de F1", cat: "Consultas", run: (*msgCtx).cmdF1})
	add(&command{name: "http", aliases: []string{}, usage: ".http <código>",
		desc: "Gato con el significado de un código HTTP", cat: "Diversión", run: (*msgCtx).cmdHTTP})
	add(&command{name: "dato", aliases: []string{}, usage: ".dato",
		desc: "Dato curioso al azar", cat: "Diversión", run: (*msgCtx).cmdDato})
	add(&command{name: "perro", aliases: []string{}, usage: ".perro",
		desc: "Foto de un perro", cat: "Diversión", run: (*msgCtx).cmdPerro})
	add(&command{name: "gato", aliases: []string{}, usage: ".gato",
		desc: "Foto de un gato", cat: "Diversión", run: (*msgCtx).cmdGato})
	add(&command{name: "zorro", aliases: []string{}, usage: ".zorro",
		desc: "Foto de un zorro", cat: "Diversión", run: (*msgCtx).cmdZorro})
	add(&command{name: "chiste", aliases: []string{}, usage: ".chiste",
		desc: "Un chiste malo", cat: "Diversión", run: (*msgCtx).cmdChiste})
	add(&command{name: "consejo", aliases: []string{}, usage: ".consejo",
		desc: "Un consejo al azar", cat: "Diversión", run: (*msgCtx).cmdConsejo})
	add(&command{name: "aburrido", aliases: []string{}, usage: ".aburrido",
		desc: "Una actividad para no aburrirte", cat: "Diversión", run: (*msgCtx).cmdAburrido})

	// Portados de los scrapers nuevos (noviembre 2025)
	add(&command{name: "tebakgambar", aliases: []string{"tebak", "tg"}, usage: ".tebakgambar [nivel|evento] [número]",
		desc: "Adivina la imagen del juego Tebak Gambar", cat: "Diversión", run: (*msgCtx).cmdTebakGambar})
	add(&command{name: "jawab", aliases: []string{"respuesta", "revelar"}, usage: ".jawab",
		desc: "Revela la respuesta del tebak gambar", cat: "Diversión", run: (*msgCtx).cmdJawab})
	add(&command{name: "lrc", aliases: []string{"letrasync"}, usage: ".lrc <artista> - <canción>",
		desc: "Envía la letra sincronizada (.lrc) por Musixmatch", cat: "Consultas", run: (*msgCtx).cmdLRC})
	add(&command{name: "bili", aliases: []string{"bilibili"}, usage: ".bili <búsqueda>",
		desc: "Busca videos en Bilibili", cat: "Consultas", run: (*msgCtx).cmdBili})
	add(&command{name: "bilitop", aliases: []string{"bilianime"}, usage: ".bilitop",
		desc: "Animes en tendencia de Bilibili", cat: "Consultas", run: (*msgCtx).cmdBiliTop})
	add(&command{name: "komik", aliases: []string{"komikcast"}, usage: ".komik <búsqueda> | .komik ultimos | .komik info <slug>",
		desc: "Busca cómics en Komikcast", cat: "Consultas", run: (*msgCtx).cmdKomik})
}

func (app *App) findCommand(name string) *command {
	return app.byName[strings.ToLower(strings.TrimSpace(name))]
}

// ─────────────────────────── Comandos: general ───────────────────────────

func (c *msgCtx) cmdMenu() {
	if !repliableChat(c.chat) {
		return
	}
	menu := c.app.menuText(c.info.PushName)
	// Un solo mensaje: la imagen del menú lleva el menú completo como pie de
	// foto, así la foto y el texto llegan juntos. Si WhatsApp rechaza la imagen,
	// el mismo menú va como texto, también en una sola burbuja.
	if len(menuBanner) > 0 {
		err := c.sendImageData(menuBanner, "image/jpeg", menu)
		if err == nil {
			return
		}
		fmt.Println("⚠️  No pude enviar el menú con la imagen:", err)
	}
	if _, err := sendText(c.client, c.chat, menu); err != nil {
		fmt.Printf("⚠️  No se pudo enviar el menú a %s: %v\n", c.chat, err)
	}
}

// themeCatEmoji pone la decoración de cada categoría del menú.
func themeCatEmoji(cat string) string {
	switch cat {
	case "General":
		return "🐟"
	case "Utilidades":
		return "🐚"
	case "Multimedia":
		return "🎨"
	case "Descargas":
		return "🎵"
	case "Consultas":
		return "🔎"
	case "Diversión":
		return "🎉"
	case "Grupos":
		return "👥"
	case "IA":
		return "🤖"
	case "Notas":
		return "📝"
	case "Extras":
		return "✨"
	}
	return "🦈"
}

// menuText arma el menú completo en un solo mensaje: todas las categorías y
// comandos juntos, sin páginas ni mensajes sueltos.
func (app *App) menuText(name string) string {
	if name == "" {
		name = "amigo"
	}
	p := string(prefixes[0])
	var sb strings.Builder
	sb.WriteString("🦈🌊━━━━━━━━━━━━━━━━━━━━━🌊🦈\n")
	sb.WriteString("    ｡ﾟ•┈୨ 🦈 *G U R A   B O T* 🦈 ୧┈•ﾟ｡\n")
	fmt.Fprintf(&sb, "          🌊 v%s · aaa~ 💙\n", botVersion)
	sb.WriteString("🦈🌊━━━━━━━━━━━━━━━━━━━━━🌊🦈\n\n")
	fmt.Fprintf(&sb, "👤 ¡Hola, *%s*!\n", clampText(name, 40))
	fmt.Fprintf(&sb, "🔑 Prefijo: *%s*  ·  🌊 Todo el menú, en un solo mensaje\n\n", p)

	lastCat := ""
	for _, cmd := range app.cmds {
		if cmd.cat != lastCat {
			if lastCat != "" {
				sb.WriteString("╰────────────────────\n\n")
			}
			fmt.Fprintf(&sb, "╭─ %s *%s*\n", themeCatEmoji(cmd.cat), cmd.cat)
			lastCat = cmd.cat
		}
		fmt.Fprintf(&sb, "│ 🦈 %s%s — %s\n", p, cmd.name, cmd.desc)
	}
	if lastCat != "" {
		sb.WriteString("╰────────────────────\n")
	}
	sb.WriteString("\n🦈🌊━━━━━━━━━━━━━━━━━━━━━🌊🦈\n")
	fmt.Fprintf(&sb, "💡 %shelp <comando> para ver el detalle.\n", p)
	sb.WriteString("🦈 aaa~ ¡a darle! 💙")
	return sb.String()
}

func (c *msgCtx) cmdHelp() {
	name := strings.TrimPrefix(strings.TrimSpace(c.args), string(prefixes[0]))
	if name == "" {
		c.reply(fmt.Sprintf("🦈 Uso: %shelp <comando>\nEjemplo: %shelp sticker", string(prefixes[0]), string(prefixes[0])))
		return
	}
	cmd := c.app.findCommand(name)
	if cmd == nil {
		c.reply("❓ No existe el comando *" + name + "*.")
		return
	}

	perm := "Todos"
	switch {
	case cmd.ownerOnly:
		perm = "Solo el dueño"
	case cmd.adminOnly:
		perm = "Administradores del grupo"
	case cmd.groupOnly:
		perm = "Solo en grupos"
	}

	var sb strings.Builder
	sb.WriteString("🦈🌊━━━━━━━━━━━━━━━🌊🦈\n")
	fmt.Fprintf(&sb, "🦈 *%s* %s\n", cmd.name, themeCatEmoji(cmd.cat))
	sb.WriteString("🦈🌊━━━━━━━━━━━━━━━🌊🦈\n\n")
	fmt.Fprintf(&sb, "• 🌊 Descripción: %s\n", cmd.desc)
	fmt.Fprintf(&sb, "• 🎣 Uso: %s\n", cmd.usage)
	fmt.Fprintf(&sb, "• 🐚 Categoría: %s %s\n", themeCatEmoji(cmd.cat), cmd.cat)
	fmt.Fprintf(&sb, "• 🛡️ Permisos: %s\n", perm)
	if len(cmd.aliases) > 0 {
		fmt.Fprintf(&sb, "• Alias: %s\n", strings.Join(cmd.aliases, ", "))
	}
	c.reply(sb.String())
}

func (c *msgCtx) cmdPing() {
	start := time.Now()
	resp, err := sendText(c.client, c.chat, "🏓 Midiendo latencia...")
	if err != nil {
		return
	}
	latency := time.Since(start)
	sb := fmt.Sprintf(
		"🏓 *Pong!*\n\n• Latencia: *%d ms*\n• Uptime: *%s*\n• Versión: *v%s*\n• Conexión: *%s*\n• Go: *%s*",
		latency.Milliseconds(),
		formatUptime(time.Since(startTime)),
		botVersion,
		conexion(c.client),
		runtime.Version(),
	)
	if bat := batteryLine(); bat != "" {
		sb += "\n" + bat
	}
	// Un solo mensaje: se edita el "Midiendo latencia..." en vez de mandar otro.
	c.editText(resp.ID, sb)
}

func (c *msgCtx) cmdVersion() {
	checked, latest, lastErr, applied := updStatus.get()

	// Si nadie ha consultado GitHub todavía (nadie llamó a .update y el
	// comprobador automático aún no arrancó), se consulta ahora sin bloquear
	// mucho: son 8 segundos de margen.
	if checked.IsZero() {
		tag, _, _, err := fetchLatestRelease(8 * time.Second)
		updStatus.set(tag, err)
		checked, latest, lastErr, applied = updStatus.get()
	}

	server := "sin consultar"
	switch {
	case lastErr != "":
		server = "no pude consultar GitHub (" + clampText(lastErr, 90) + ")"
	case latest != "" && isNewerVersion(latest, botVersion):
		server = latest + " — hay una nueva"
	case latest != "":
		server = latest + " — al día"
	}

	auto := fmt.Sprintf("activada, revisa cada %.0f h", updateEvery.Hours())
	if !autoUpdate {
		auto = "desactivada (AUTO_UPDATE=off)"
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "🤖 *%s* v%s\n\n", botName, botVersion)
	fmt.Fprintf(&sb, "• Plataforma: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(&sb, "• Compilado con: %s\n", runtime.Version())
	fmt.Fprintf(&sb, "• Encendido: %s\n", formatUptime(time.Since(startTime)))
	fmt.Fprintf(&sb, "• Versión: %s\n", server)
	fmt.Fprintf(&sb, "• Actualización automática: %s\n", auto)
	if !checked.IsZero() {
		fmt.Fprintf(&sb, "• Última comprobación: %s\n", checked.Format("02/01/2006 15:04"))
	}
	if applied != "" {
		fmt.Fprintf(&sb, "• Última instalada sola: %s\n", applied)
	}
	if latest != "" && isNewerVersion(latest, botVersion) {
		fmt.Fprintf(&sb, "\n⬆️ Escribe *%supdate* para actualizar ya.", string(prefixes[0]))
	}
	c.reply(sb.String())
}

// cmdOnion manda el enlace .onion del panel en vivo y su dirección local.
func (c *msgCtx) cmdOnion() {
	var sb strings.Builder
	sb.WriteString("🧅 *Panel en vivo*\n\n")
	if u := onionURL(); u != "" {
		fmt.Fprintf(&sb, "🌐 URL onion:\n```%s```\n\n", u)
		check := onionCheckState()
		if check.Msg == "" {
			check = checkOnionPage(u, 25*time.Second)
			setOnionCheck(check)
		}
		if check.OK {
			fmt.Fprintf(&sb, "✅ Prueba desde el bot: %s\n", check.Msg)
		} else {
			fmt.Fprintf(&sb, "⚠️ Prueba desde el bot: %s\n", check.Msg)
		}
		if !check.At.IsZero() {
			fmt.Fprintf(&sb, "🕒 Última prueba: hace %s (el panel la repite cada minuto)\n", time.Since(check.At).Round(time.Second))
		}
		sb.WriteString("\n")
		if lines := onionDiagLines(); len(lines) > 0 {
			sb.WriteString("🔎 Diagnóstico:\n")
			for _, l := range lines {
				fmt.Fprintf(&sb, "• %s\n", l)
			}
			sb.WriteString("\n")
		}
		if pct, last := torBootstrap(onionLogPath()); pct < 100 {
			fmt.Fprintf(&sb, "⚠️ Tor va por el %d%% de arranque. El .onion abre al llegar al 100%%.\n", pct)
			if last != "" {
				fmt.Fprintf(&sb, "Último aviso de Tor: %s\n", clampText(last, 200))
			}
			sb.WriteString("\n")
		}
		sb.WriteString("📱 Solo abre con *Tor Browser* (o Orbot en Android). Chrome, Safari, Edge y el navegador normal del teléfono no abren direcciones .onion: dicen que la URL no es válida.\n\n")
		sb.WriteString("📋 Copia la dirección completa y pégala en la barra de Tor Browser. No la escribas a mano.\n\n")
	} else if !torWanted() {
		sb.WriteString("Tor está apagado (TOR=off), así que no hay URL onion.\n\n")
	} else {
		pct, last := torBootstrap(onionLogPath())
		fmt.Fprintf(&sb, "El .onion todavía no está listo (Tor va por el %d%%).\n", pct)
		if last != "" {
			fmt.Fprintf(&sb, "Último aviso de Tor: %s\n", clampText(last, 200))
		}
		estado := "no existe"
		if _, err := os.Stat(filepath.Join(onionDirPath(), "hostname")); err == nil {
			estado = "existe"
		}
		fmt.Fprintf(&sb, "📁 %s/hostname: %s\n", onionDirPath(), estado)
		for _, l := range torLogLastLines(3) {
			fmt.Fprintf(&sb, "• %s\n", clampText(l, 160))
		}
		sb.WriteString("\n")
	}
	fmt.Fprintf(&sb, "🔌 En el propio teléfono: %s\n", webLocalURL())
	c.reply(sb.String())
}

func (c *msgCtx) cmdUpdate() {
	if owner != "" && !isOwnerJID(c.sender) {
		c.reply("⛔ Solo el dueño del bot puede actualizarlo.")
		return
	}

	hud.updateStart("", botVersion, "🔍 Buscando la versión más reciente")
	defer hud.updateDone()

	c.progressID = c.progress("🔄 Buscando la versión más reciente...")

	root, err := os.Getwd()
	if err != nil {
		c.say("❌ No pude obtener la carpeta del bot: " + err.Error())
		return
	}

	// En un hosting gratis no hay Go ni suelen dejar instalar nada. Si no se
	// puede compilar, se baja el binario ya hecho de la última release.
	goBin, err := exec.LookPath("go")
	if err != nil {
		c.updateFromRelease()
		return
	}

	before, err := runCmd(root, "git", "rev-parse", "HEAD")
	if err != nil {
		c.updateFromRelease()
		return
	}

	hud.updateStep("📥 Descargando el código nuevo de GitHub")
	pullOut, err := runCmd(root, "git", "pull", "--ff-only")
	if err != nil {
		c.say("❌ Error al descargar la actualización:\n" + codeBlock(pullOut+"\n"+err.Error(), 900))
		return
	}

	after, _ := runCmd(root, "git", "rev-parse", "HEAD")
	if strings.TrimSpace(before) == strings.TrimSpace(after) {
		c.say(fmt.Sprintf("✅ Ya estás en la versión más reciente (v%s, %s).", botVersion, shortHash(after)))
		return
	}

	hud.updateStep("⚙️ Compilando la versión nueva (esto tarda un poco)")
	c.say("📦 Código nuevo descargado. Compilando...")

	if out, err := runCmd(root, goBin, "mod", "tidy"); err != nil {
		c.say("❌ Error al preparar dependencias:\n" + codeBlock(out+"\n"+err.Error(), 900))
		return
	}

	newBin := filepath.Join(root, exeName()+".new")
	if out, err := runCmd(root, goBin, "build", "-trimpath", "-ldflags", "-s -w", "-o", newBin, "."); err != nil {
		_ = os.Remove(newBin)
		c.say("❌ Error al compilar la nueva versión:\n" + codeBlock(out+"\n"+err.Error(), 900))
		return
	}

	restartPath := filepath.Join(root, exeName())
	if err := os.Rename(newBin, restartPath); err != nil {
		restartPath = newBin
	}

	hud.updateStep("♻️ Reiniciando el bot")
	c.say(fmt.Sprintf("✅ Actualizado al último commit (%s).\n\n♻️ Reiniciando el bot...", shortHash(after)))
	time.Sleep(500 * time.Millisecond)

	if err := restartSelf(restartPath); err != nil {
		c.say("⚠️ No pude reiniciar solo: " + err.Error() + "\nReinicia el bot a mano.")
		return
	}
	os.Exit(0)
}

// ghRelease es lo mínimo que necesitamos de la API de GitHub.
type ghRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"assets"`
}

// githubRequest crea una petición a la API de GitHub, con token si lo hay.
func githubRequest(u string) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", botName+"/"+botVersion)
	req.Header.Set("Accept", "application/vnd.github+json")
	if githubToken != "" {
		req.Header.Set("Authorization", "Bearer "+githubToken)
	}
	return req, nil
}

// releaseAssetName es el nombre del binario que publica el workflow para este
// sistema (por ejemplo botgo-linux-amd64).
func releaseAssetName() string {
	arch := runtime.GOARCH
	if runtime.GOOS == "linux" && arch == "arm" {
		arch = "armv7"
	}
	name := "botgo-" + runtime.GOOS + "-" + arch
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

// updateFromRelease se usa cuando no hay Go (hostings gratuitos): descarga el
// binario ya compilado de la última release y se reinicia con él. No necesita
// git, ni Go, ni instalar dependencias.
func (c *msgCtx) updateFromRelease() {
	exe, err := selfExecutable()
	if err != nil {
		c.say("❌ " + err.Error())
		return
	}

	tag, assetName, assetURL, err := fetchLatestRelease(30 * time.Second)
	if err != nil {
		updStatus.set("", err)
		c.say("❌ " + err.Error())
		return
	}
	updStatus.set(tag, nil)
	if !isNewerVersion(tag, botVersion) {
		c.say(fmt.Sprintf("✅ Ya estás en la versión más reciente (v%s).", botVersion))
		return
	}

	hud.updateStart(tag, botVersion, "📥 Descargando el binario "+assetName)
	defer hud.updateDone()

	c.say("📥 Descargando " + tag + " (" + assetName + ")...")

	tmp := exe + ".new"
	if err := downloadReleaseAssetProgress(assetURL, tmp, hud.updatePercent); err != nil {
		c.say("❌ " + err.Error())
		return
	}
	hud.updateStep("📦 Instalando " + tag)
	if err := os.Rename(tmp, exe); err != nil {
		_ = os.Remove(tmp)
		c.say("❌ No pude reemplazar el ejecutable: " + err.Error())
		return
	}
	updStatus.markApplied(tag)

	hud.updateStep("♻️ Reiniciando el bot")
	c.say(fmt.Sprintf("✅ Actualizado a %s.\n\n♻️ Reiniciando el bot...", tag))
	time.Sleep(500 * time.Millisecond)
	if err := restartSelf(exe); err != nil {
		c.say("⚠️ No pude reiniciar solo: " + err.Error())
		return
	}
	os.Exit(0)
}

// ───────────────────── Actualización automática ─────────────────────

// updateStatus recuerda la última consulta a GitHub para que .version pueda
// mostrarla sin volver a llamar a la API.
type updateStatus struct {
	mu      sync.RWMutex
	checked time.Time
	latest  string
	err     string
	applied string
}

var updStatus = &updateStatus{}

func (s *updateStatus) set(tag string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checked = time.Now()
	s.latest = tag
	if err != nil {
		s.err = err.Error()
	} else {
		s.err = ""
	}
}

func (s *updateStatus) markApplied(tag string) {
	s.mu.Lock()
	s.applied = tag
	s.mu.Unlock()
}

func (s *updateStatus) get() (time.Time, string, string, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.checked, s.latest, s.err, s.applied
}

// updateOff interpreta AUTO_UPDATE=off/no/false/0.
func updateOff(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "off", "no", "false", "nunca", "never":
		return true
	}
	return false
}

// fetchLatestRelease devuelve la etiqueta de la última release, el nombre del
// binario de este sistema y su URL de descarga.
func fetchLatestRelease(timeout time.Duration) (tag, assetName, assetURL string, err error) {
	req, err := githubRequest("https://api.github.com/repos/" + githubRepo + "/releases/latest")
	if err != nil {
		return "", "", "", err
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return "", "", "", errors.New("no pude consultar GitHub: " + err.Error())
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		// En un repo privado GitHub responde 404 aunque existan releases, para
		// no revelar que existen: sin token esto casi siempre es falta de token.
		if githubToken == "" {
			return "", "", "", errors.New("el repositorio es privado y falta GITHUB_TOKEN: crea un token con permiso Contents: Read y expórtalo antes de arrancar")
		}
		return "", "", "", errors.New("GitHub no encontró la release: revisa que haya una publicada y que el token tenga permiso Contents: Read")
	case http.StatusUnauthorized:
		return "", "", "", errors.New("GITHUB_TOKEN no es válido o venció: genera otro con permiso Contents: Read")
	default:
		return "", "", "", fmt.Errorf("GitHub respondió HTTP %d. Si el repositorio es privado, define GITHUB_TOKEN.", resp.StatusCode)
	}

	var rel ghRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&rel); err != nil {
		return "", "", "", errors.New("no pude leer la respuesta de GitHub: " + err.Error())
	}
	tag = strings.TrimSpace(rel.TagName)
	if tag == "" {
		return "", "", "", errors.New("la última release no tiene etiqueta")
	}

	want := releaseAssetName()
	for _, a := range rel.Assets {
		if a.Name == want {
			u := fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/%d", githubRepo, a.ID)
			return tag, want, u, nil
		}
	}
	return tag, want, "", fmt.Errorf("la versión %s no trae binario para %s/%s", tag, runtime.GOOS, runtime.GOARCH)
}

// downloadReleaseAsset baja el binario de la release a dst con permisos de
// ejecución. Se limita a 200 MB por si la respuesta viniera mal.
func downloadReleaseAsset(assetURL, dst string) error {
	return downloadReleaseAssetProgress(assetURL, dst, nil)
}

// downloadReleaseAssetProgress es igual, pero avisa del porcentaje descargado
// para que la consola dibuje la barra de la actualización.
func downloadReleaseAssetProgress(assetURL, dst string, progress func(int)) error {
	req, err := githubRequest(assetURL)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/octet-stream")

	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
	if err != nil {
		return errors.New("no pude descargar el binario: " + err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub respondió HTTP %d al descargar el binario", resp.StatusCode)
	}

	f, err := os.Create(dst)
	if err != nil {
		return errors.New("no pude escribir junto al ejecutable: " + err.Error())
	}
	pw := &progressWriter{w: f, total: resp.ContentLength, cb: progress}
	n, copyErr := io.Copy(pw, io.LimitReader(resp.Body, 200<<20))
	if copyErr == nil && progress != nil {
		progress(100)
	}
	closeErr := f.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil || n == 0 {
		_ = os.Remove(dst)
		if copyErr == nil {
			copyErr = errors.New("la descarga quedó vacía")
		}
		return errors.New("error al guardar el binario: " + copyErr.Error())
	}
	if err := os.Chmod(dst, 0o755); err != nil {
		_ = os.Remove(dst)
		return errors.New("no pude dar permisos al binario: " + err.Error())
	}
	return nil
}

// progressWriter cuenta los bytes escritos y avisa del porcentaje cuando cambia.
type progressWriter struct {
	w     io.Writer
	total int64
	done  int64
	last  int
	cb    func(int)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.done += int64(n)
	if p.cb != nil && p.total > 0 {
		pct := int(p.done * 100 / p.total)
		if pct > 100 {
			pct = 100
		}
		if pct != p.last {
			p.last = pct
			p.cb(pct)
		}
	}
	return n, err
}

// selfExecutable devuelve la ruta real del binario en ejecución. Con `go run`
// vive en una carpeta temporal, así que no se puede reemplazar en caliente.
func selfExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", errors.New("no pude localizar el ejecutable: " + err.Error())
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if strings.Contains(filepath.ToSlash(exe), "go-build") {
		return "", errors.New("estoy corriendo con `go run`, así que no puedo reemplazarme solo")
	}
	return exe, nil
}

// isNewerVersion compara etiquetas tipo v1.8.0 contra botVersion.
func isNewerVersion(remote, local string) bool {
	r, l := parseVersion(remote), parseVersion(local)
	if len(r) == 0 || len(l) == 0 {
		return strings.TrimPrefix(strings.TrimSpace(remote), "v") != strings.TrimSpace(local)
	}
	for i := 0; i < len(r) || i < len(l); i++ {
		var a, b int
		if i < len(r) {
			a = r[i]
		}
		if i < len(l) {
			b = l[i]
		}
		if a != b {
			return a > b
		}
	}
	return false
}

func parseVersion(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if v == "" {
		return nil
	}
	out := make([]int, 0, 3)
	for _, part := range strings.Split(v, ".") {
		n, err := strconv.Atoi(strings.TrimFunc(part, func(r rune) bool { return r < '0' || r > '9' }))
		if err != nil {
			return nil
		}
		out = append(out, n)
	}
	return out
}

// autoUpdateOnce consulta la última release y, si es más nueva que esta
// compilación, la instala y reinicia el bot con ella.
func autoUpdateOnce() (tag string, applied bool, err error) {
	exe, err := selfExecutable()
	if err != nil {
		return "", false, err
	}
	tag, assetName, assetURL, err := fetchLatestRelease(30 * time.Second)
	if err != nil {
		return "", false, err
	}
	updStatus.set(tag, nil)
	if !isNewerVersion(tag, botVersion) {
		return tag, false, nil
	}
	if assetURL == "" {
		return tag, false, fmt.Errorf("la versión %s no trae binario para %s/%s", tag, runtime.GOOS, runtime.GOARCH)
	}

	hud.updateStart(tag, botVersion, "📥 Descargando el binario "+assetName)
	defer hud.updateDone()
	tmp := exe + ".new"
	if err := downloadReleaseAssetProgress(assetURL, tmp, hud.updatePercent); err != nil {
		return tag, false, err
	}
	hud.updateStep("📦 Instalando " + tag)
	if err := os.Rename(tmp, exe); err != nil {
		_ = os.Remove(tmp)
		return tag, false, errors.New("no pude reemplazar el ejecutable: " + err.Error())
	}
	updStatus.markApplied(tag)
	hud.updateStep("♻️ Reiniciando con " + tag)
	if err := restartSelf(exe); err != nil {
		return tag, false, errors.New("quedó instalada, pero no pude reiniciar solo (reinicia a mano): " + err.Error())
	}
	return tag, true, nil
}

// startAutoUpdater revisa la última release al arrancar y cada UPDATE_INTERVAL
// horas. Si hay una nueva, la instala, avisa al dueño y se reinicia solo.
func startAutoUpdater(app *App) {
	if !autoUpdate {
		fmt.Println("🔕 Actualización automática desactivada (AUTO_UPDATE=off).")
		return
	}
	fmt.Printf("🔄 Actualización automática activa (revisa cada %.0f h).\n", updateEvery.Hours())
	if githubToken == "" {
		fmt.Println("🔓 Sin GITHUB_TOKEN: solo funciona si el repositorio de las releases es público.")
	} else {
		fmt.Println("🔐 GITHUB_TOKEN configurado para consultar las releases.")
	}

	go func() {
		// No se toca nada hasta que la sesión de WhatsApp esté conectada: en
		// una instalación nueva el bot puede estar pidiendo el código de
		// vinculación y un reinicio ahí solo estorba.
		for i := 0; i < 60 && (app.client == nil || !app.client.IsLoggedIn()); i++ {
			time.Sleep(15 * time.Second)
		}
		time.Sleep(updateFirstCheck)
		lastErr := ""
		for {
			tag, applied, err := autoUpdateOnce()
			switch {
			case applied:
				notifyOwner(app, fmt.Sprintf("⬆️ *%s* se actualizó a %s.\n♻️ Reiniciando...", botName, tag))
				fmt.Println("♻️  Reiniciando con la versión", tag)
				time.Sleep(800 * time.Millisecond)
				os.Exit(0)
			case err != nil:
				// Solo se avisa cuando el error cambia, para no spamear.
				if err.Error() != lastErr {
					lastErr = err.Error()
					updStatus.set("", err)
					fmt.Println("⚠️  Actualización automática:", err)
					notifyOwner(app, "⚠️ No pude actualizar el bot: "+err.Error())
				}
			default:
				lastErr = ""
				fmt.Printf("✅ Al día: v%s es la última versión.\n", botVersion)
			}
			time.Sleep(updateEvery)
		}
	}()
}

// notifyOwner avisa al dueño por WhatsApp, si hay número configurado.
func notifyOwner(app *App, text string) {
	if owner == "" || app == nil || app.client == nil || !app.client.IsLoggedIn() {
		return
	}
	if _, err := sendText(app.client, types.NewJID(owner, types.DefaultUserServer), text); err != nil {
		fmt.Println("⚠️  No pude avisar al dueño:", err)
	}
}

// ─────────────────────────── Comandos: multimedia ───────────────────────────

func (c *msgCtx) cmdSticker() {
	var imgMsg *waE2E.ImageMessage
	var vidMsg *waE2E.VideoMessage

	m := c.evt.Message
	switch {
	case m.GetImageMessage() != nil:
		imgMsg = m.GetImageMessage()
	case m.GetVideoMessage() != nil:
		vidMsg = m.GetVideoMessage()
	default:
		if ci := contextInfo(m); ci != nil && ci.GetStanzaID() != "" {
			if quoted := c.app.media.get(ci.GetStanzaID()); quoted != nil {
				imgMsg, vidMsg = quoted.GetImageMessage(), quoted.GetVideoMessage()
			}
		}
	}

	if imgMsg == nil && vidMsg == nil {
		c.reply(fmt.Sprintf("🖼️ Manda una imagen con el texto *%ssticker* o responde a una imagen/video con *%ssticker*.",
			string(prefixes[0]), string(prefixes[0])))
		return
	}

	if imgMsg.GetFileLength() > 16<<20 || vidMsg.GetFileLength() > 16<<20 {
		c.reply("❌ El archivo es muy grande (máximo 16 MB).")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var raw []byte
	var err error
	if imgMsg != nil {
		raw, err = c.client.Download(ctx, imgMsg)
	} else {
		raw = vidMsg.GetJPEGThumbnail()
		if len(raw) == 0 {
			c.reply("❌ No pude leer el video. Prueba con una imagen.")
			return
		}
	}
	if err != nil {
		c.reply("❌ No pude descargar el archivo: " + err.Error())
		return
	}

	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		c.reply("❌ Formato no compatible. Usa JPG, PNG, GIF o WebP.")
		return
	}

	sticker, err := makeSticker(img)
	if err != nil {
		c.reply("❌ No pude crear el sticker: " + err.Error())
		return
	}

	if err := c.sendSticker(sticker); err != nil {
		c.reply("❌ No pude enviar el sticker: " + err.Error())
	}
}

func makeAudioSticker(src image.Image) ([]byte, error) {
	const size = 512

	scale := math.Min(float64(size)/float64(src.Bounds().Dx()), float64(size)/float64(src.Bounds().Dy()))
	nw, nh := int(math.Round(float64(src.Bounds().Dx())*scale)), int(math.Round(float64(src.Bounds().Dy())*scale))
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	offX, offY := (size-nw)/2, (size-nh)/2

	canvas := image.NewRGBA(image.Rect(0, 0, size, size))
	draw.CatmullRom.Scale(canvas, image.Rect(offX, offY, offX+nw, offY+nh), src, src.Bounds(), draw.Over, nil)

	half := make([]byte, size*size*4)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			i := (y*size + x) * 4
			r, g, b, a := canvas.At(x, y).RGBA()
			half[i] = byte(r >> 8)
			half[i+1] = byte(g >> 8)
			half[i+2] = byte(b >> 8)
			half[i+3] = byte(a >> 8)
		}
	}
	return half, nil
}

func makeSticker(src image.Image) ([]byte, error) {
	const size = 512
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("imagen vacía")
	}

	scale := math.Min(float64(size)/float64(w), float64(size)/float64(h))
	nw, nh := int(math.Round(float64(w)*scale)), int(math.Round(float64(h)*scale))
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	offX, offY := (size-nw)/2, (size-nh)/2

	canvas := image.NewRGBA(image.Rect(0, 0, size, size))
	draw.CatmullRom.Scale(canvas, image.Rect(offX, offY, offX+nw, offY+nh), src, b, draw.Over, nil)

	encode := func(quality int) ([]byte, error) {
		var buf bytes.Buffer
		if err := gowebp.Encode(&buf, canvas, &gowebp.Options{Lossy: true, Quality: float32(quality)}); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}

	out, err := encode(80)
	if err != nil {
		return nil, err
	}
	if len(out) > 100_000 {
		if out, err = encode(55); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// audioSession almacena la configuración del creador del sticker en memoria.
type audioSession struct {
	packname string
	author   string
}

var (
	audioSessionsMu sync.Mutex
	audioSessions   = make(map[string]*audioSession) // clave: chat.JID.String()
)

// cmdSetAudioSticker guarda en memoria el nombre del paquete y del autor del
// sticker de audio para reutilizarlos con .audiosticker. Sin argumentos muestra
// la sesión actual.
func (c *msgCtx) cmdSetAudioSticker() {
	fields := strings.Fields(strings.TrimSpace(c.args))
	if len(fields) == 0 {
		audioSessionsMu.Lock()
		s, ok := audioSessions[c.chat.String()]
		audioSessionsMu.Unlock()
		if !ok || s == nil {
			c.reply("🎨 No hay sesión de Audio Sticker guardada.\nUso: *" + string(prefixes[0]) + "setaudiosticker <paquete> [autor]*")
			return
		}
		c.reply("🎨 Audio Sticker: paquete *" + clampText(s.packname, 40) + "* por *" + clampText(s.author, 30) + "*")
		return
	}

	author := "Botgo"
	if len(fields) > 1 {
		author = strings.Join(fields[1:], " ")
	}
	audioSessionsMu.Lock()
	audioSessions[c.chat.String()] = &audioSession{packname: fields[0], author: author}
	audioSessionsMu.Unlock()
	c.reply("✅ Audio Sticker configurado: paquete *" + clampText(fields[0], 40) + "* por *" + clampText(author, 30) + "*")
}

// audioStickerSession devuelve la sesión del chat actual y la completa con los
// valores por defecto si faltan datos.
func (c *msgCtx) audioStickerSession() audioSession {
	audioSessionsMu.Lock()
	defer audioSessionsMu.Unlock()
	s, ok := audioSessions[c.chat.String()]
	if !ok || s == nil {
		s = &audioSession{}
		audioSessions[c.chat.String()] = s
	}
	if s.packname == "" {
		s.packname = botName
	}
	if s.author == "" {
		s.author = "Botgo"
	}
	return *s
}

// quotedMessage devuelve el mensaje citado, si el bot todavía lo tiene en caché.
func (c *msgCtx) quotedMessage() *waE2E.Message {
	if c.evt == nil {
		return nil
	}
	ci := contextInfo(c.evt.Message)
	if ci == nil || ci.GetStanzaID() == "" {
		return nil
	}
	if m := c.app.media.get(ci.GetStanzaID()); m != nil {
		return m
	}
	// WhatsApp suele incluir el mensaje citado: sirve cuando la caché ya lo
	// soltó (por ejemplo, al responder a un sticker viejo con .toimg).
	return ci.GetQuotedMessage()
}

// findQuotedAudio busca el audio: primero en el mensaje citado y, si no hay
// cita, en el propio mensaje. Sirve tanto para responder con un audio como para
// responder a un audio con una imagen.
func (c *msgCtx) findQuotedAudio() *waE2E.AudioMessage {
	if m := c.quotedMessage(); m != nil && m.GetAudioMessage() != nil {
		return m.GetAudioMessage()
	}
	if c.evt != nil && c.evt.Message != nil && c.evt.Message.GetAudioMessage() != nil {
		return c.evt.Message.GetAudioMessage()
	}
	return nil
}

// downloadAudio baja el audio de un mensaje de WhatsApp.
func (c *msgCtx) downloadAudio(m *waE2E.AudioMessage) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	return c.client.Download(ctx, m)
}

// findVisual busca la imagen o el video (citado o propio) que dará forma al
// sticker y lo decodifica. Devuelve nil sin error si no hay nada visual.
func (c *msgCtx) findVisual() (image.Image, error) {
	msg := c.quotedMessage()
	if msg == nil || (msg.GetImageMessage() == nil && msg.GetVideoMessage() == nil) {
		if c.evt != nil {
			msg = c.evt.Message
		}
	}
	if msg == nil {
		return nil, nil
	}

	var raw []byte
	switch {
	case msg.GetImageMessage() != nil:
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		data, err := c.client.Download(ctx, msg.GetImageMessage())
		if err != nil {
			return nil, err
		}
		raw = data
	case msg.GetVideoMessage() != nil:
		raw = msg.GetVideoMessage().GetJPEGThumbnail()
		if len(raw) == 0 {
			return nil, fmt.Errorf("el video no trae miniatura")
		}
	default:
		return nil, nil
	}

	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	return img, nil
}

// defaultStickerCanvas es el fondo 512×512 que se usa cuando el usuario manda
// solo el audio, sin imagen ni video.
func defaultStickerCanvas() image.Image {
	const size = 512
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := 0; y < size; y++ {
		t := float64(y) / float64(size-1)
		r := uint8(18 + 40*t)
		g := uint8(24 + 90*t)
		b := uint8(60 + 120*t)
		for x := 0; x < size; x++ {
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	return img
}

// hasFFmpeg indica si ffmpeg está instalado en el sistema.
func hasFFmpeg() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// toOpus convierte cualquier audio al opus que envía WhatsApp, recortado a
// 25 segundos como máximo.
func toOpus(data []byte) ([]byte, error) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, fmt.Errorf("ffmpeg no está instalado")
	}

	dir, err := os.MkdirTemp(downloadRoot(), "audio-opus-")
	if err != nil {
		if dir, err = os.MkdirTemp("", "audio-opus-"); err != nil {
			return nil, err
		}
	}
	defer os.RemoveAll(dir)

	in := filepath.Join(dir, "entrada")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return nil, err
	}
	out := filepath.Join(dir, "salida.opus")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin,
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", in,
		"-t", "25",
		"-vn",
		"-c:a", "libopus", "-b:a", "32k", "-ar", "48000", "-ac", "2",
		"-f", "ogg",
		out)
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return os.ReadFile(out)
}

// probeDurationFromData escribe los bytes en un temporal y usa ffprobe
// (probeDuration) para sacar la duración real del audio.
func probeDurationFromData(data []byte) float64 {
	dir, err := os.MkdirTemp(downloadRoot(), "audio-dur-")
	if err != nil {
		if dir, err = os.MkdirTemp("", "audio-dur-"); err != nil {
			return 0
		}
	}
	defer os.RemoveAll(dir)

	path := filepath.Join(dir, "audio.opus")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return 0
	}
	return probeDuration(path)
}

// stickerExif arma el EXIF que WhatsApp lee para mostrar el paquete y el autor.
func stickerExif(packname, author string) []byte {
	payload, err := json.Marshal(map[string]any{
		"sticker": map[string]string{"packname": packname, "author": author},
	})
	if err != nil {
		payload = []byte("{}")
	}
	header := []byte{
		'I', 'I', 0x2a, 0x00, 0x08, 0x00, 0x00, 0x00,
		0x01, 0x00, 0x41, 0x57, 0x07, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
	return append(header, payload...)
}

// applyStickerMetadata inserta el chunk EXIF con el paquete y el autor dentro
// del WebP, que es de donde WhatsApp saca esos datos.
func applyStickerMetadata(webp []byte, packname, author string) []byte {
	if len(webp) < 12 || string(webp[0:4]) != "RIFF" || string(webp[8:12]) != "WEBP" {
		return webp
	}

	exif := stickerExif(packname, author)
	chunk := make([]byte, 0, 8+len(exif)+1)
	chunk = append(chunk, 'E', 'X', 'I', 'F')
	size := make([]byte, 4)
	binary.LittleEndian.PutUint32(size, uint32(len(exif)))
	chunk = append(chunk, size...)
	chunk = append(chunk, exif...)
	if len(exif)%2 == 1 {
		chunk = append(chunk, 0)
	}

	out := make([]byte, 0, len(webp)+len(chunk))
	out = append(out, webp[:12]...)
	out = append(out, chunk...)
	out = append(out, webp[12:]...)
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(out)-8))
	return out
}

// sendStickerAndAudio sube el sticker y su audio y los envía: primero el
// sticker y después la nota de voz respondiendo a él.
func (c *msgCtx) sendStickerAndAudio(webp, audio []byte, secs float64) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	respSticker, err := c.client.Upload(ctx, webp, whatsmeow.MediaImage)
	if err != nil {
		return fmt.Errorf("sticker: %w", err)
	}
	sticker := &waE2E.Message{StickerMessage: &waE2E.StickerMessage{
		URL:           proto.String(respSticker.URL),
		DirectPath:    proto.String(respSticker.DirectPath),
		MediaKey:      respSticker.MediaKey,
		FileEncSHA256: respSticker.FileEncSHA256,
		FileSHA256:    respSticker.FileSHA256,
		FileLength:    proto.Uint64(respSticker.FileLength),
		Mimetype:      proto.String("image/webp"),
		Width:         proto.Uint32(512),
		Height:        proto.Uint32(512),
		IsAnimated:    proto.Bool(false),
	}}
	sent, err := c.client.SendMessage(ctx, c.chat, sticker)
	if err != nil {
		return fmt.Errorf("sticker: %w", err)
	}

	respAudio, err := c.client.Upload(ctx, audio, whatsmeow.MediaAudio)
	if err != nil {
		return fmt.Errorf("audio: %w", err)
	}
	ci := &waE2E.ContextInfo{
		StanzaID:      proto.String(string(sent.ID)),
		QuotedMessage: sticker,
	}
	if c.client.Store != nil && c.client.Store.ID != nil {
		ci.Participant = proto.String(c.client.Store.ID.String())
	}
	voice := &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		URL:           proto.String(respAudio.URL),
		DirectPath:    proto.String(respAudio.DirectPath),
		MediaKey:      respAudio.MediaKey,
		FileEncSHA256: respAudio.FileEncSHA256,
		FileSHA256:    respAudio.FileSHA256,
		FileLength:    proto.Uint64(respAudio.FileLength),
		Mimetype:      proto.String("audio/ogg; codecs=opus"),
		Seconds:       secondsPtr(secs),
		PTT:           proto.Bool(true),
		ContextInfo:   ci,
	}}
	if _, err := c.client.SendMessage(ctx, c.chat, voice); err != nil {
		return fmt.Errorf("audio: %w", err)
	}
	return nil
}

// cmdAudioSticker crea el sticker de 512×512 y lo envía junto al audio citado
// (convertido a opus, 25 s como máximo). El visual puede ser la imagen o el
// video citado; si solo hay audio se usa un fondo por defecto.
func (c *msgCtx) cmdAudioSticker() {
	audioMsg := c.findQuotedAudio()
	if audioMsg == nil {
		c.reply("🎵 Responde a un audio (o mándalo con el comando) para crear el *Audio Sticker*.")
		return
	}
	if audioMsg.GetFileLength() > 32<<20 {
		c.reply("❌ El audio es muy grande (máximo 32 MB).")
		return
	}
	if !hasFFmpeg() {
		// Se instala solo, de fondo: el comando funciona al reintentar.
		ensureTool("ffmpeg")
		c.reply("⏳ Preparando el conversor de audio, prueba otra vez en un minuto.")
		return
	}

	img, err := c.findVisual()
	if err != nil {
		c.reply("❌ No pude leer la imagen del sticker: " + err.Error())
		return
	}

	c.reply("🎨 Creando el sticker de audio...")

	raw, err := c.downloadAudio(audioMsg)
	if err != nil {
		c.reply("❌ No pude descargar el audio: " + err.Error())
		return
	}

	opus, err := toOpus(raw)
	if err != nil {
		c.reply("❌ No pude convertir el audio a opus: " + err.Error())
		return
	}

	if img == nil {
		img = defaultStickerCanvas()
	}
	webp, err := makeSticker(img)
	if err != nil {
		c.reply("❌ No pude crear el sticker: " + err.Error())
		return
	}

	session := c.audioStickerSession()
	webp = applyStickerMetadata(webp, session.packname, session.author)

	if err := c.sendStickerAndAudio(webp, opus, probeDurationFromData(opus)); err != nil {
		c.reply("❌ No pude enviar el sticker de audio: " + err.Error())
	}
}

func (c *msgCtx) sendSticker(webp []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	resp, err := c.client.Upload(ctx, webp, whatsmeow.MediaImage)
	if err != nil {
		return err
	}
	msg := &waE2E.Message{StickerMessage: &waE2E.StickerMessage{
		URL:           proto.String(resp.URL),
		DirectPath:    proto.String(resp.DirectPath),
		MediaKey:      resp.MediaKey,
		FileEncSHA256: resp.FileEncSHA256,
		FileSHA256:    resp.FileSHA256,
		FileLength:    proto.Uint64(resp.FileLength),
		Mimetype:      proto.String("image/webp"),
		Width:         proto.Uint32(512),
		Height:        proto.Uint32(512),
		IsAnimated:    proto.Bool(false),
	}}
	_, err = c.client.SendMessage(ctx, c.chat, msg)
	return err
}

func (c *msgCtx) sendImagePNG(png []byte, caption string) error {
	return c.sendImageData(png, "image/png", caption)
}

// sendImageData sube y manda una imagen con el mime indicado.
func (c *msgCtx) sendImageData(data []byte, mime, caption string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	resp, err := c.client.Upload(ctx, data, whatsmeow.MediaImage)
	if err != nil {
		return err
	}
	msg := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		URL:           proto.String(resp.URL),
		DirectPath:    proto.String(resp.DirectPath),
		MediaKey:      resp.MediaKey,
		FileEncSHA256: resp.FileEncSHA256,
		FileSHA256:    resp.FileSHA256,
		FileLength:    proto.Uint64(resp.FileLength),
		Mimetype:      proto.String(mime),
		Caption:       proto.String(caption),
	}}
	_, err = c.client.SendMessage(ctx, c.chat, msg)
	return err
}

// ─────────────────────────── Comandos: descargas ───────────────────────────

type dlInfo struct {
	path     string
	title    string
	duration float64
}

func (c *msgCtx) cmdPlay()  { c.downloadMedia(false) }
func (c *msgCtx) cmdVideo() { c.downloadMedia(true) }

// react pone una reacción al mensaje del usuario (vacío la quita): ⏳ mientras
// descarga y 🎧/🎬 o ❌ al terminar, para que se vea el progreso sin escribir.
func (c *msgCtx) react(emoji string) {
	if c.client == nil || c.info.ID == "" {
		return
	}
	destino := c.sender
	if destino.IsEmpty() {
		destino = c.chat
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := c.client.SendMessage(ctx, c.chat, c.client.BuildReaction(c.chat, destino, c.info.ID, emoji)); err != nil {
		fmt.Printf("⚠️  reacción %q: %v\n", emoji, err)
	}
}

func (c *msgCtx) downloadMedia(video bool) {
	arg := strings.TrimSpace(c.args)
	height := 480
	if video {
		fields := strings.Fields(arg)
		if len(fields) > 1 {
			if h, err := strconv.Atoi(fields[len(fields)-1]); err == nil {
				switch h {
				case 360, 480, 720:
					height = h
					arg = strings.TrimSpace(strings.TrimSuffix(arg, fields[len(fields)-1]))
				}
			}
		}
	}
	if arg == "" {
		cmdName := "play"
		if video {
			cmdName = "video"
		}
		c.reply("Uso: " + c.app.findCommand(cmdName).usage)
		return
	}

	// ⏳ mientras baja el archivo y 🎧/🎬 o ❌ cuando termina.
	c.react("⏳")
	defer func() {
		if !c.mediaOK {
			c.react("❌")
			return
		}
		if video {
			c.react("🎬")
		} else {
			c.react("🎧")
		}
	}()

	target, _, platform := resolveTarget(arg)
	switch platform {
	case "YouTube":
		// Siempre por API: sin yt-dlp, ffmpeg ni binarios externos.
		c.youtubeAPI(video, height, arg)
	case "TikTok":
		if !video {
			c.noAudioAPI("TikTok")
			return
		}
		c.tiktokAPIDownload(target)
	case "Facebook":
		if !video {
			c.noAudioAPI("Facebook")
			return
		}
		c.facebookAPIDownload(target)
	case "Instagram":
		if !video {
			c.noAudioAPI("Instagram")
			return
		}
		c.instagramAPIDownload(target)
	case "X":
		c.reply("❌ X/Twitter no tiene API de descarga en este bot. Para video usa YouTube, TikTok, Facebook o Instagram.")
	default:
		c.reply("❌ No reconozco ese enlace. `.play` y `.play2` usan APIs: YouTube, TikTok, Facebook e Instagram.")
	}
}

// noAudioAPI explica que el audio de las APIs solo existe para YouTube.
func (c *msgCtx) noAudioAPI(platform string) {
	c.reply("🎧 El audio por API solo está disponible para YouTube.\nPara *" + platform + "* usa `.play2 <enlace>` (video) o el comando dedicado.")
}

// tiktokAPIDownload baja el video con la API de tikwm, sin yt-dlp.
func (c *msgCtx) tiktokAPIDownload(link string) {
	c.reply("⬇️ Descargando de *TikTok*...")
	items, caption, err := tikwmVideo(link)
	if err != nil {
		c.reply("❌ " + clampText(err.Error(), 500))
		return
	}
	if err := c.sendMediaItems(items, clampText(caption, 200)); err != nil {
		c.reply("❌ No pude enviar el video: " + err.Error())
	}
}

// facebookAPIDownload usa solo la API de YOSOYYO (nada de yt-dlp).
func (c *msgCtx) facebookAPIDownload(link string) {
	c.reply("⬇️ Descargando de *Facebook*...")
	res, err := yosoJSON("/api/facebook", map[string]string{"url": link}, 120*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	result := jm(res)
	links := jm(result["links"])
	video := firstText(jtext(links["HD"]), jtext(links["SD"]))
	if video == "" {
		c.reply("❌ La API de Facebook no devolvió el video. Revisa que sea público.")
		return
	}
	if err := c.sendVideoURL(video, "🎬 "+firstText(jtext(result["title"]), "Facebook")); err != nil {
		c.fail(err)
	}
}

// instagramAPIDownload usa solo la API de YOSOYYO (nada de yt-dlp).
func (c *msgCtx) instagramAPIDownload(link string) {
	c.reply("⬇️ Descargando de *Instagram*...")
	res, err := yosoJSON("/api/instagram", map[string]string{"url": link}, 120*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	result := jm(res)
	for _, entry := range ja(result["media"]) {
		m := jm(entry)
		if !strings.EqualFold(jtext(m["type"]), "video") {
			continue
		}
		u := jtext(m["url"])
		if u == "" {
			continue
		}
		data, err := downloadWithProgress("el video de Instagram", u, maxVideoSize)
		if err != nil {
			continue
		}
		caption := "🎬 " + firstText(jtext(result["title"]), "Instagram")
		if user := jtext(result["username"]); user != "" {
			caption += "\n👤 @" + user
		}
		if err := c.sendMediaItem(mediaItem{data: data, video: true, mime: "video/mp4", caption: caption}); err != nil {
			c.fail(err)
		}
		return
	}
	c.reply("❌ La API de Instagram no devolvió un video en ese enlace.")
}

func (c *msgCtx) sendAudioFile(data []byte, info dlInfo) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	resp, err := c.client.Upload(ctx, data, whatsmeow.MediaAudio)
	if err != nil {
		return err
	}
	msg := &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		URL:           proto.String(resp.URL),
		DirectPath:    proto.String(resp.DirectPath),
		MediaKey:      resp.MediaKey,
		FileEncSHA256: resp.FileEncSHA256,
		FileSHA256:    resp.FileSHA256,
		FileLength:    proto.Uint64(resp.FileLength),
		Mimetype:      proto.String("audio/mpeg"),
		Seconds:       secondsPtr(info.duration),
		PTT:           proto.Bool(false),
	}}
	_, err = c.client.SendMessage(ctx, c.chat, msg)
	c.mediaOK = err == nil
	return err
}

func (c *msgCtx) sendVideoFile(data []byte, info dlInfo) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	resp, err := c.client.Upload(ctx, data, whatsmeow.MediaVideo)
	if err != nil {
		return err
	}
	caption := clampText(info.title, 200)
	msg := &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
		URL:           proto.String(resp.URL),
		DirectPath:    proto.String(resp.DirectPath),
		MediaKey:      resp.MediaKey,
		FileEncSHA256: resp.FileEncSHA256,
		FileSHA256:    resp.FileSHA256,
		FileLength:    proto.Uint64(resp.FileLength),
		Mimetype:      proto.String("video/mp4"),
		Seconds:       secondsPtr(info.duration),
		Caption:       proto.String(caption),
	}}
	_, err = c.client.SendMessage(ctx, c.chat, msg)
	c.mediaOK = err == nil
	return err
}

// ─────────────────────────── Descargas: TikTok, Kwai y Pinterest ───────────────────────────

const browserUA = "Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Mobile Safari/537.36"

var (
	mediaHTTP  = &http.Client{Timeout: 90 * time.Second}
	errTooBig  = errors.New("archivo demasiado grande")
	pinImageRe = regexp.MustCompile(`https://i\.pinimg\.com/(?:originals|\d+x)/([0-9a-f]{2})/([0-9a-f]{2})/([0-9a-f]{2})/([0-9a-f]{32})\.(jpg|jpeg|png|webp|gif)"`)
	pinVideoRe = regexp.MustCompile(`https://v1\.pinimg\.com/videos/[^"\\\s]+?\.mp4`)
	pinAnyRe   = regexp.MustCompile(`https://i\.pinimg\.com/(?:originals|\d+x)/([0-9a-f]{2})/([0-9a-f]{2})/([0-9a-f]{2})/([0-9a-f]{32})\.(jpg|jpeg|png|webp|gif)`)
	kwaiMp4Re  = regexp.MustCompile(`https://[^"\\\s]+?\.mp4[^"\\\s]*`)

	htmlReplacer = strings.NewReplacer("&amp;", "&", "&quot;", "\"", "&#39;", "'", "&lt;", "<", "&gt;", ">")
)

// mediaItem es una imagen o un video listo para subir a WhatsApp.
type mediaItem struct {
	data    []byte
	video   bool
	mime    string
	caption string
}

func looksLikeLink(s string) bool {
	l := strings.ToLower(strings.TrimSpace(s))
	if strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://") {
		return true
	}
	return strings.Contains(l, ".") && !strings.ContainsAny(l, " \t")
}

// fetchBytes descarga una URL con una UA de navegador y corta si pasa del límite.
func fetchBytes(u string, limit int64) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept-Language", "es-ES,es;q=0.9,en;q=0.8")
	resp, err := mediaHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errTooBig
	}
	return data, nil
}

// fetchBytesProgress es como fetchBytes, pero avisa del avance con los bytes ya
// leídos y el total que anuncia el servidor (-1 si no lo dice).
func fetchBytesProgress(u string, limit int64, onProgress func(done, total int64)) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept-Language", "es-ES,es;q=0.9,en;q=0.8")
	resp, err := mediaHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var buf bytes.Buffer
	if resp.ContentLength > 0 && resp.ContentLength <= limit {
		buf.Grow(int(resp.ContentLength))
	}
	pw := &dlWriter{w: &buf, total: resp.ContentLength, last: -1, cb: onProgress}
	if onProgress != nil {
		onProgress(0, resp.ContentLength)
	}
	n, err := io.Copy(pw, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if n > limit {
		return nil, errTooBig
	}
	return buf.Bytes(), nil
}

// dlWriter cuenta los bytes y avisa del avance sin inundar la consola: llama al
// callback cuando cambia el porcentaje (o cada 250 ms si no hay total).
type dlWriter struct {
	w     io.Writer
	total int64
	done  int64
	last  int
	at    time.Time
	cb    func(done, total int64)
}

func (p *dlWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.done += int64(n)
	if p.cb == nil {
		return n, err
	}
	pct := -1
	if p.total > 0 {
		pct = int(p.done * 100 / p.total)
		if pct > 100 {
			pct = 100
		}
	}
	if pct != p.last || time.Since(p.at) >= 250*time.Millisecond {
		p.last = pct
		p.at = time.Now()
		p.cb(p.done, p.total)
	}
	return n, err
}

// downloadWithProgress baja un archivo y muestra en la consola una barra de esa
// descarga: "empezando descarga", avance en tiempo real y 100 % al terminar,
// justo antes de enviarlo al chat.
func downloadWithProgress(label, u string, limit int64) ([]byte, error) {
	id := hud.dlStart(label)
	data, err := fetchBytesProgress(u, limit, func(done, total int64) {
		hud.dlAdd(id, done, total)
	})
	if err != nil {
		hud.dlEnd(id, false, err.Error())
		return nil, err
	}
	hud.dlEnd(id, true, "")
	return data, nil
}

func imageSize(data []byte) (uint32, uint32) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0
	}
	return uint32(cfg.Width), uint32(cfg.Height)
}

// ── Álbum de WhatsApp ──

func (c *msgCtx) sendMediaItem(it mediaItem) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	kind := whatsmeow.MediaImage
	mime := it.mime
	if it.video {
		kind = whatsmeow.MediaVideo
		if mime == "" {
			mime = "video/mp4"
		}
	} else if mime == "" {
		mime = http.DetectContentType(it.data)
	}

	resp, err := c.client.Upload(ctx, it.data, kind)
	if err != nil {
		return err
	}

	msg := &waE2E.Message{}
	if it.video {
		msg.VideoMessage = &waE2E.VideoMessage{
			URL:           proto.String(resp.URL),
			DirectPath:    proto.String(resp.DirectPath),
			MediaKey:      resp.MediaKey,
			FileEncSHA256: resp.FileEncSHA256,
			FileSHA256:    resp.FileSHA256,
			FileLength:    proto.Uint64(resp.FileLength),
			Mimetype:      proto.String(mime),
			Caption:       proto.String(clampText(it.caption, 200)),
		}
	} else {
		w, h := imageSize(it.data)
		img := &waE2E.ImageMessage{
			URL:           proto.String(resp.URL),
			DirectPath:    proto.String(resp.DirectPath),
			MediaKey:      resp.MediaKey,
			FileEncSHA256: resp.FileEncSHA256,
			FileSHA256:    resp.FileSHA256,
			FileLength:    proto.Uint64(resp.FileLength),
			Mimetype:      proto.String(mime),
			Caption:       proto.String(clampText(it.caption, 200)),
		}
		if w > 0 && h > 0 {
			img.Width = proto.Uint32(w)
			img.Height = proto.Uint32(h)
		}
		msg.ImageMessage = img
	}

	_, err = c.client.SendMessage(ctx, c.chat, msg)
	c.mediaOK = err == nil
	return err
}

// sendMediaItems envía uno o varios archivos. Con dos o más arma un álbum:
// primero el mensaje AlbumMessage (con los conteos) y luego cada medio con su
// MessageAssociation apuntando al ID del padre.
func (c *msgCtx) sendMediaItems(items []mediaItem, caption string) error {
	if len(items) == 0 {
		return fmt.Errorf("no hay archivos para enviar")
	}
	if caption != "" {
		items[0].caption = caption
	}
	if len(items) == 1 {
		return c.sendMediaItem(items[0])
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	type uploaded struct {
		item       mediaItem
		url        string
		directPath string
		mediaKey   []byte
		encSHA     []byte
		sha        []byte
		length     uint64
	}
	ups := make([]uploaded, 0, len(items))
	for _, it := range items {
		kind := whatsmeow.MediaImage
		if it.video {
			kind = whatsmeow.MediaVideo
		}
		resp, err := c.client.Upload(ctx, it.data, kind)
		if err != nil {
			return err
		}
		ups = append(ups, uploaded{it, resp.URL, resp.DirectPath, resp.MediaKey, resp.FileEncSHA256, resp.FileSHA256, resp.FileLength})
	}

	var images, videos uint32
	for _, u := range ups {
		if u.item.video {
			videos++
		} else {
			images++
		}
	}

	parent, err := c.client.SendMessage(ctx, c.chat, &waE2E.Message{AlbumMessage: &waE2E.AlbumMessage{
		ExpectedImageCount: proto.Uint32(images),
		ExpectedVideoCount: proto.Uint32(videos),
	}})
	if err != nil {
		return err
	}

	assoc := waE2E.MessageAssociation_MEDIA_ALBUM
	parentKey := &waCommon.MessageKey{
		RemoteJID: proto.String(c.chat.String()),
		FromMe:    proto.Bool(true),
		ID:        proto.String(parent.ID),
	}

	for i, u := range ups {
		assocInfo := &waE2E.MessageContextInfo{MessageAssociation: &waE2E.MessageAssociation{
			AssociationType:  &assoc,
			ParentMessageKey: parentKey,
			MessageIndex:     proto.Int32(int32(i)),
		}}
		cap := ""
		if i == 0 {
			cap = clampText(u.item.caption, 200)
		}

		msg := &waE2E.Message{MessageContextInfo: assocInfo}
		if u.item.video {
			msg.VideoMessage = &waE2E.VideoMessage{
				URL: proto.String(u.url), DirectPath: proto.String(u.directPath),
				MediaKey: u.mediaKey, FileEncSHA256: u.encSHA, FileSHA256: u.sha,
				FileLength: proto.Uint64(u.length), Mimetype: proto.String("video/mp4"),
				Caption: proto.String(cap),
			}
		} else {
			mime := u.item.mime
			if mime == "" {
				mime = http.DetectContentType(u.item.data)
			}
			img := &waE2E.ImageMessage{
				URL: proto.String(u.url), DirectPath: proto.String(u.directPath),
				MediaKey: u.mediaKey, FileEncSHA256: u.encSHA, FileSHA256: u.sha,
				FileLength: proto.Uint64(u.length), Mimetype: proto.String(mime),
				Caption: proto.String(cap),
			}
			if w, h := imageSize(u.item.data); w > 0 && h > 0 {
				img.Width = proto.Uint32(w)
				img.Height = proto.Uint32(h)
			}
			msg.ImageMessage = img
		}
		if _, err := c.client.SendMessage(ctx, c.chat, msg); err != nil {
			return err
		}
	}
	c.mediaOK = true
	return nil
}

// ── TikTok ──

func (c *msgCtx) cmdTikTok() {
	arg := strings.TrimSpace(c.args)
	if arg == "" {
		c.reply("Uso: " + c.app.findCommand("tiktok").usage)
		return
	}
	link := arg
	if i := strings.IndexAny(link, " \t"); i > 0 {
		link = link[:i]
	}
	if !looksLikeLink(link) {
		c.reply("🔗 TikTok no tiene búsqueda por texto: pásame el enlace del video.\nPara buscar por texto usa `.play <texto>` (YouTube).")
		return
	}
	c.downloadMedia(true)
}

// ── Kwai ──

func (c *msgCtx) cmdKwai() {
	arg := strings.TrimSpace(c.args)
	if arg == "" {
		c.reply("Uso: " + c.app.findCommand("kwai").usage)
		return
	}
	if !looksLikeLink(arg) {
		c.reply("🔗 Kwai no tiene búsqueda por texto: mándame el enlace del video (kwai.com/... o k.kwai.com/...).")
		return
	}

	target := arg
	if !strings.HasPrefix(strings.ToLower(target), "http") {
		target = "https://" + target
	}

	c.reply("⬇️ Descargando de *Kwai*...")

	page, err := fetchBytes(target, 4<<20)
	if err != nil {
		c.reply("❌ No pude abrir el enlace: " + err.Error())
		return
	}
	src := kwaiVideoURL(string(page))
	if src == "" {
		c.reply("❌ No encontré el video en esa página. Puede ser privado, eliminado o no estar disponible en tu región.")
		return
	}

	data, err := downloadWithProgress("el video de Kwai", src, maxVideoSize)
	if err != nil {
		if errors.Is(err, errTooBig) {
			c.reply("📦 El video supera el límite de *50 MB*.")
		} else {
			c.reply("❌ No pude descargar el video: " + err.Error())
		}
		return
	}

	if err := c.sendMediaItems([]mediaItem{{data: data, video: true, mime: "video/mp4"}}, clampText(pageTitle(string(page)), 200)); err != nil {
		c.reply("❌ No pude enviar el video: " + err.Error())
	}
}

// kwaiVideoURL busca el contentUrl del JSON-LD de la página del video.
func kwaiVideoURL(page string) string {
	if i := strings.Index(page, "contentUrl"); i >= 0 {
		rest := page[i:]
		if s := strings.Index(rest, "http"); s >= 0 {
			u := rest[s:]
			if e := strings.IndexAny(u, "\"\\"); e > 0 {
				u = u[:e]
			}
			u = strings.ReplaceAll(u, "\\/", "/")
			if strings.Contains(u, ".mp4") {
				return u
			}
		}
	}
	for _, m := range kwaiMp4Re.FindAllString(page, -1) {
		return strings.ReplaceAll(m, "\\/", "/")
	}
	return ""
}

func pageTitle(page string) string {
	i := strings.Index(page, "<title>")
	if i < 0 {
		return ""
	}
	rest := page[i+len("<title>"):]
	j := strings.Index(rest, "</title>")
	if j < 0 {
		return ""
	}
	t := strings.TrimSpace(rest[:j])
	if k := strings.LastIndex(t, "|"); k > 0 {
		t = strings.TrimSpace(t[:k])
	}
	return htmlReplacer.Replace(t)
}

// ── Pinterest ──

func (c *msgCtx) cmdPinterest() {
	arg := strings.TrimSpace(c.args)
	if arg == "" {
		c.reply("Uso: " + c.app.findCommand("pinterest").usage)
		return
	}
	if looksLikeLink(arg) || strings.Contains(strings.ToLower(arg), "pin.it") {
		c.pinterestLink(arg)
		return
	}
	c.pinterestSearch(arg)
}

func (c *msgCtx) pinterestLink(raw string) {
	target := raw
	if !strings.HasPrefix(strings.ToLower(target), "http") {
		target = "https://" + target
	}

	c.reply("⬇️ Descargando de *Pinterest*...")

	page, err := fetchBytes(target, 8<<20)
	if err != nil {
		c.reply("❌ No pude abrir el enlace: " + err.Error())
		return
	}
	singlePin := strings.Contains(strings.ToLower(target), "/pin/")
	items := pinterestItems(string(page), singlePin)
	if len(items) == 0 {
		c.reply("❌ No encontré imágenes ni videos en ese enlace. Prueba con el enlace directo de un pin o tablero.")
		return
	}
	if len(items) > 10 {
		items = items[:10]
	}
	if err := c.sendMediaItems(items, clampText(pageTitle(string(page)), 200)); err != nil {
		c.reply("❌ No pude enviar los archivos: " + err.Error())
	}
}

func pinterestOrig(u string) string {
	for _, size := range []string{"/236x/", "/237x/", "/474x/", "/564x/", "/736x/"} {
		if strings.Contains(u, size) {
			return strings.Replace(u, size, "/originals/", 1)
		}
	}
	return u
}

// pinterestItems saca los medios de una página de pin o de tablero. En un pin
// con video se manda el video; en tableros se arma un álbum de imágenes.
func pinterestItems(page string, singlePin bool) []mediaItem {
	if singlePin {
		if vids := pinVideoRe.FindAllString(page, -1); len(vids) > 0 {
			best := ""
			for _, v := range vids {
				if !strings.Contains(v, "expMp4") {
					best = v
					break
				}
			}
			if best == "" {
				best = vids[0]
			}
			if data, err := downloadWithProgress("el video de Pinterest", best, maxVideoSize); err == nil {
				return []mediaItem{{data: data, video: true, mime: "video/mp4"}}
			}
		}
	}

	var items []mediaItem
	seen := make(map[string]bool)
	for _, m := range pinImageRe.FindAllStringSubmatch(page, -1) {
		hash := m[4]
		if seen[hash] {
			continue
		}
		seen[hash] = true
		u := fmt.Sprintf("https://i.pinimg.com/originals/%s/%s/%s/%s.%s", m[1], m[2], m[3], hash, m[5])
		data, err := downloadWithProgress("una imagen de Pinterest", u, maxAudioSize)
		if err != nil {
			continue
		}
		items = append(items, mediaItem{data: data})
		if len(items) >= 10 {
			break
		}
	}
	return items
}

type pinterestSearchResult struct {
	ResourceResponse struct {
		Data struct {
			Results []struct {
				ID     string `json:"id"`
				Images map[string]struct {
					URL string `json:"url"`
				} `json:"images"`
			} `json:"results"`
		} `json:"data"`
	} `json:"resource_response"`
}

// pinterestSearch busca imágenes en Pinterest con dos rutas: primero el buscador
// interno y, si responde 403 o nada, el render de la misma página vía r.jina.ai.
func (c *msgCtx) pinterestSearch(q string) {
	c.reply("🔎 Buscando en Pinterest: *" + clampText(q, 120) + "*")

	urls, apiErr := pinterestSearchYoso(q)
	if len(urls) == 0 {
		urls, apiErr = pinterestSearchAPI(q)
	}
	if len(urls) == 0 {
		urls, _ = pinterestSearchJina(q)
	}
	if len(urls) == 0 {
		if apiErr != nil {
			c.reply("⚠️ Pinterest bloqueó la búsqueda directa y el respaldo no devolvió resultados.\nMándame el enlace de un pin o de un tablero.")
		} else {
			c.reply("🔍 No encontré resultados para *" + clampText(q, 120) + "*.")
		}
		return
	}

	var items []mediaItem
	for _, u := range urls {
		data, err := downloadWithProgress("una imagen de Pinterest", pinterestOrig(u), maxAudioSize)
		if err != nil {
			if data, err = downloadWithProgress("una imagen de Pinterest", u, maxAudioSize); err != nil {
				continue
			}
		}
		items = append(items, mediaItem{data: data})
		if len(items) >= 10 {
			break
		}
	}

	if len(items) == 0 {
		c.reply("❌ Pinterest devolvió resultados pero no pude descargarlos. Intenta de nuevo.")
		return
	}
	if err := c.sendMediaItems(items, "🔎 Resultados de: "+clampText(q, 120)); err != nil {
		c.reply("❌ No pude enviar los archivos: " + err.Error())
	}
}

// pinterestSearchYoso busca con la API de YOSOYYO: es la ruta rápida, porque no
// hace scraping ni depende de r.jina.ai.
func pinterestSearchYoso(q string) ([]string, error) {
	res, err := yosoJSON("/api/pinterest", map[string]string{"q": q, "limite": "10"}, 90*time.Second)
	if err != nil {
		return nil, err
	}
	var urls []string
	for _, item := range ja(res) {
		m := jm(item)
		if strings.EqualFold(jtext(m["tipo"]), "video") {
			continue
		}
		if u := firstText(jtext(m["descarga"]), jtext(m["url"])); strings.HasPrefix(u, "http") {
			urls = append(urls, u)
		}
	}
	return urls, nil
}

// pinterestSearchAPI usa el buscador interno de Pinterest (puede dar 403).
func pinterestSearchAPI(q string) ([]string, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	cl := &http.Client{Timeout: 30 * time.Second, Jar: jar}

	home, err := http.NewRequest(http.MethodGet, "https://www.pinterest.com/", nil)
	if err != nil {
		return nil, err
	}
	home.Header.Set("User-Agent", browserUA)
	if resp, err := cl.Do(home); err == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
	}

	csrf := ""
	if u, err := url.Parse("https://www.pinterest.com/"); err == nil {
		for _, ck := range jar.Cookies(u) {
			if ck.Name == "csrftoken" {
				csrf = ck.Value
			}
		}
	}

	opts, _ := json.Marshal(map[string]any{
		"options": map[string]any{"query": q, "scope": "pins", "page_size": 10},
		"context": map[string]any{},
	})
	api := "https://www.pinterest.com/resource/BaseSearchResource/get/?source_url=" +
		url.QueryEscape("/search/pins/?q="+q) + "&data=" + url.QueryEscape(string(opts))

	req, err := http.NewRequest(http.MethodGet, api, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Pinterest-AppState", "active")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Referer", "https://www.pinterest.com/search/pins/?q="+url.QueryEscape(q))
	if csrf != "" {
		req.Header.Set("X-CSRFToken", csrf)
	}

	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var out pinterestSearchResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, err
	}

	var urls []string
	for _, r := range out.ResourceResponse.Data.Results {
		for _, size := range []string{"orig", "736x", "564x", "474x", "236x"} {
			if img, ok := r.Images[size]; ok && img.URL != "" {
				urls = append(urls, img.URL)
				break
			}
		}
		if len(urls) >= 10 {
			break
		}
	}
	return urls, nil
}

// pinterestSearchJina renderiza la página de búsqueda con r.jina.ai (evita el 403
// del buscador interno) y saca las miniaturas de i.pinimg.com.
func pinterestSearchJina(q string) ([]string, error) {
	target := "https://www.pinterest.com/search/pins/?q=" + url.QueryEscape(q)
	page, err := fetchBytes("https://r.jina.ai/"+target, 8<<20)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var urls []string
	for _, m := range pinAnyRe.FindAllStringSubmatch(string(page), -1) {
		hash := m[4]
		if seen[hash] {
			continue
		}
		seen[hash] = true
		urls = append(urls, fmt.Sprintf("https://i.pinimg.com/originals/%s/%s/%s/%s.%s", m[1], m[2], m[3], hash, m[5]))
		if len(urls) >= 10 {
			break
		}
	}
	return urls, nil
}

func resolveTarget(raw string) (target string, search bool, platform string) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return "", false, ""
	}
	lower := strings.ToLower(t)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return t, false, detectPlatform(t)
	}
	if strings.ContainsAny(t, " \t") || !strings.Contains(t, ".") {
		return "ytsearch1:" + t, true, "YouTube"
	}
	u := "https://" + t
	return u, false, detectPlatform(u)
}

func detectPlatform(raw string) string {
	host := strings.ToLower(raw)
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		host = strings.ToLower(u.Host)
	}
	switch {
	case strings.Contains(host, "youtube.com"), strings.Contains(host, "youtu.be"):
		return "YouTube"
	case strings.Contains(host, "tiktok.com"):
		return "TikTok"
	case strings.Contains(host, "facebook.com"), strings.Contains(host, "fb.watch"), host == "fb.com":
		return "Facebook"
	case strings.Contains(host, "instagram.com"):
		return "Instagram"
	case strings.Contains(host, "twitter.com"), strings.Contains(host, "x.com"):
		return "X"
	case strings.Contains(host, "kwai.com"), strings.Contains(host, "kwai-video.com"):
		return "Kwai"
	}
	return "ese enlace"
}

// probeDuration saca la duración con ffprobe (viene con ffmpeg) si no vino en los metadatos.
func probeDuration(path string) float64 {
	bin, err := exec.LookPath("ffprobe")
	if err != nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin,
		"-v", "error", "-show_entries", "format=duration", "-of", "default=nw=1:nk=1", path).Output()
	if err != nil {
		return 0
	}
	d, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return d
}

func secondsPtr(d float64) *uint32 {
	if d <= 0 {
		return nil
	}
	return proto.Uint32(uint32(math.Round(d)))
}

func tailOutput(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) > max {
		s = s[len(s)-max:]
	}
	return s
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	d, exp := float64(n), 0
	for d >= unit && exp < 3 {
		d /= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", d, "KMGT"[exp-1])
}

func downloadRoot() string {
	return filepath.Join(filepath.Dir(dbPath), "tmp")
}

// cleanDownloadsOlderThan borra de sessions/tmp lo que lleve más de `age` sin
// tocarse y devuelve cuántas entradas quitó.
func cleanDownloadsOlderThan(age time.Duration) int {
	entries, err := os.ReadDir(downloadRoot())
	if err != nil {
		return 0
	}
	removed := 0
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		if time.Since(info.ModTime()) > age {
			if os.RemoveAll(filepath.Join(downloadRoot(), e.Name())) == nil {
				removed++
			}
		}
	}
	return removed
}

// cleanOldDownloads borra restos de descargas interrumpidas (más de 3 h).
func cleanOldDownloads() { cleanDownloadsOlderThan(3 * time.Hour) }

// cleanStaleBinaries quita los botgo.new que deja una actualización a medias.
func cleanStaleBinaries() {
	exe, err := selfExecutable()
	if err != nil {
		return
	}
	dir := filepath.Dir(exe)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".new") {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// startJanitor limpia cada CLEAN_INTERVAL horas las descargas que lleven más de
// CLEAN_AFTER horas y los binarios .new de actualizaciones que no terminaron.
func startJanitor() {
	every := time.Duration(envInt("CLEAN_INTERVAL", 6)) * time.Hour
	if every < time.Hour {
		every = 6 * time.Hour
	}
	after := time.Duration(envInt("CLEAN_AFTER", 3)) * time.Hour
	if after < 30*time.Minute {
		after = 3 * time.Hour
	}
	go func() {
		for {
			time.Sleep(every)
			if n := cleanDownloadsOlderThan(after); n > 0 && strings.EqualFold(logLevel, "DEBUG") {
				fmt.Printf("🧹 Limpieza: %d archivo(s) temporal(es) borrado(s).\n", n)
			}
			cleanStaleBinaries()
		}
	}()
}

// ──────────────── Errores: registro local y reporte al repositorio ────────────────
//
// Cada fallo real se apunta en sessions/errores.log y, si hay GITHUB_TOKEN con
// permiso Contents: Read and write, además se sube a errores/ultimos.md en la
// rama main del repositorio. Así las fallas quedan en una página del propio
// repositorio y se pueden revisar (y arreglar) sin mirar la consola del teléfono.

const errorReportRemote = "errores/ultimos.md"

var (
	errorReportOn = !updateOff(envOr("ERROR_REPORT", "on"))
	errorEveryMin = time.Duration(envInt("ERROR_REPORT_MIN", 10)) * time.Minute
	errorKeep     = envInt("ERROR_REPORT_MAX", 40)
	errorLocalLog = filepath.Join(sessionDir, "errores.log")
	errorAPIBase  = "https://api.github.com" // las pruebas lo apuntan a un servidor local
	errorHTTP     = &http.Client{Timeout: 30 * time.Second}
	errorSeen     = map[string]time.Time{}
	errorQueue    []errorEntry
	errorMu       sync.Mutex
	errorLastTry  time.Time

	// secretRe oculta claves que vengan dentro de una URL y digitsRe los
	// números de teléfono, para no publicar datos de nadie en el repositorio.
	secretRe = regexp.MustCompile(`(?i)((?:token|key|apikey|api_key|secret|password|clave)=)[^&\s"']+`)
	digitsRe = regexp.MustCompile(`\b\d{9,15}\b`)
)

// errorEntry es un error ya redactado, listo para el reporte.
type errorEntry struct {
	when  time.Time
	where string
	text  string
}

// reportError apunta un fallo: copia local siempre y cola para el repositorio.
// Los repetidos se agrupan durante 6 horas para no llenar el archivo.
func reportError(where string, err error) {
	if err == nil || !errorReportOn {
		return
	}
	text := redactError(err.Error())
	if strings.TrimSpace(text) == "" {
		return
	}
	key := where + "|" + text
	now := time.Now()

	errorMu.Lock()
	if t, ok := errorSeen[key]; ok && now.Sub(t) < 6*time.Hour {
		errorMu.Unlock()
		return
	}
	if len(errorSeen) > 500 {
		errorSeen = map[string]time.Time{}
	}
	errorSeen[key] = now
	errorQueue = append(errorQueue, errorEntry{when: now, where: where, text: text})
	if len(errorQueue) > 200 {
		errorQueue = errorQueue[len(errorQueue)-200:]
	}
	errorMu.Unlock()

	appendLocalError(where, text)
}

// redactError quita claves y teléfonos antes de guardar o publicar el error.
func redactError(s string) string {
	if githubToken != "" {
		s = strings.ReplaceAll(s, githubToken, "***")
	}
	s = secretRe.ReplaceAllString(s, "$1***")
	s = digitsRe.ReplaceAllString(s, "***")
	return clampText(strings.TrimSpace(s), 600)
}

// appendLocalError deja el fallo en sessions/errores.log, con o sin token.
func appendLocalError(where, text string) {
	f, err := os.OpenFile(errorLocalLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s [%s] %s\n", time.Now().UTC().Format(time.RFC3339), where, strings.ReplaceAll(text, "\n", " ⏎ "))
}

// startErrorReporter sube la cola al repositorio como mucho cada ERROR_REPORT_MIN
// minutos. Sin GITHUB_TOKEN solo queda la copia local, porque el repositorio es
// privado y no se puede escribir en él sin permiso.
func startErrorReporter() {
	if !errorReportOn || githubToken == "" {
		return
	}
	go func() {
		for {
			time.Sleep(time.Minute)

			errorMu.Lock()
			pending := len(errorQueue)
			wait := time.Since(errorLastTry) < errorEveryMin
			if pending > 0 && !wait {
				errorLastTry = time.Now()
			}
			errorMu.Unlock()

			if pending == 0 || wait {
				continue
			}
			if err := syncErrorReport(); err != nil && strings.EqualFold(logLevel, "DEBUG") {
				fmt.Println("📮 No pude subir los errores al repositorio:", err)
			}
		}
	}()
}

// syncErrorReport lee errores/ultimos.md, le añade la cola y lo reescribe.
func syncErrorReport() error {
	errorMu.Lock()
	if len(errorQueue) == 0 {
		errorMu.Unlock()
		return nil
	}
	batch := append([]errorEntry(nil), errorQueue...)
	errorMu.Unlock()

	sha, prev, err := fetchErrorReport()
	if err != nil {
		return err
	}
	if err := putErrorReport(mergeErrorReport(prev, batch), sha); err != nil {
		return err
	}

	errorMu.Lock()
	errorQueue = append([]errorEntry(nil), errorQueue[len(batch):]...)
	errorMu.Unlock()
	return nil
}

// fetchErrorReport descarga el archivo actual y su sha (vacío si aún no existe).
func fetchErrorReport() (string, string, error) {
	u := errorAPIBase + "/repos/" + githubRepo + "/contents/" + errorReportRemote + "?ref=main"
	req, err := githubRequest(u)
	if err != nil {
		return "", "", err
	}
	resp, err := errorHTTP.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", "", nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", "", fmt.Errorf("GITHUB_TOKEN sin permiso para escribir en el repositorio (HTTP %d): dale Contents: Read and write", resp.StatusCode)
	default:
		return "", "", fmt.Errorf("GitHub respondió HTTP %d al leer %s", resp.StatusCode, errorReportRemote)
	}

	var got struct {
		SHA     string `json:"sha"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&got); err != nil {
		return "", "", err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(got.Content, "\n", ""))
	if err != nil {
		return "", "", err
	}
	return got.SHA, string(raw), nil
}

// putErrorReport crea o reemplaza errores/ultimos.md en la rama main.
func putErrorReport(body, sha string) error {
	payload := map[string]string{
		"message": "Registra los errores del bot v" + botVersion,
		"content": base64.StdEncoding.EncodeToString([]byte(body)),
		"branch":  "main",
	}
	if sha != "" {
		payload["sha"] = sha
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPut, errorAPIBase+"/repos/"+githubRepo+"/contents/"+errorReportRemote, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", botName+"/"+botVersion)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+githubToken)

	resp, err := errorHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("GitHub respondió HTTP %d al guardar %s", resp.StatusCode, errorReportRemote)
	}
	return nil
}

// mergeErrorReport pone las entradas nuevas arriba y conserva las anteriores,
// con topes de cantidad y de tamaño para que el archivo no crezca sin fin.
func mergeErrorReport(prev string, batch []errorEntry) string {
	var old []string
	for _, ln := range strings.Split(prev, "\n") {
		if strings.HasPrefix(ln, "- `") {
			old = append(old, ln)
		}
	}

	fresh := make([]string, 0, len(batch))
	for i := len(batch) - 1; i >= 0; i-- {
		e := batch[i]
		fresh = append(fresh, fmt.Sprintf("- `%s` %s · %s",
			e.when.UTC().Format("2006-01-02 15:04:05"), e.where, strings.ReplaceAll(e.text, "\n", " ⏎ ")))
	}

	lines := append(fresh, old...)
	if len(lines) > errorKeep {
		lines = lines[:errorKeep]
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "# Errores de %s v%s\n\n", botName, botVersion)
	sb.WriteString("Este archivo lo escribe el bot solo: cada línea es un error real, con su fecha y de dónde salió.\n")
	fmt.Fprintf(&sb, "Guarda los últimos %d y se reescribe como mucho cada %s.\n\n", errorKeep, errorEveryMin)
	for _, ln := range lines {
		if sb.Len()+len(ln)+1 > 24<<10 {
			break
		}
		sb.WriteString(ln)
		sb.WriteString("\n")
	}
	return sb.String()
}

// ─────────────────────────── Comandos: letra ───────────────────────────

// lrclibLyrics busca la letra en LRCLIB (gratis, sin clave y con búsqueda
// libre: acepta tanto "artista - canción" como solo el nombre).
func lrclibLyrics(query string) (head, lyrics string, ok bool) {
	q := strings.TrimSpace(query)
	if len(q) > 200 {
		q = q[:200]
	}
	body, err := fetchBytes("https://lrclib.net/api/search?q="+url.QueryEscape(q), 4<<20)
	if err != nil {
		return "", "", false
	}
	var hits []struct {
		TrackName   string `json:"trackName"`
		ArtistName  string `json:"artistName"`
		AlbumName   string `json:"albumName"`
		PlainLyrics string `json:"plainLyrics"`
	}
	if json.Unmarshal(body, &hits) != nil {
		return "", "", false
	}
	for _, h := range hits {
		if strings.TrimSpace(h.PlainLyrics) == "" {
			continue
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "🎤 *%s*", clampText(h.TrackName, 120))
		if h.ArtistName != "" {
			fmt.Fprintf(&sb, "\n👤 %s", clampText(h.ArtistName, 120))
		}
		if h.AlbumName != "" && h.AlbumName != h.TrackName {
			fmt.Fprintf(&sb, "\n💿 %s", clampText(h.AlbumName, 120))
		}
		return sb.String(), h.PlainLyrics, true
	}
	return "", "", false
}

// sendLongText parte el texto en mensajes de tamaño cómodo sin cortar palabras
// ni líneas a la mitad.
func (c *msgCtx) sendLongText(text string) {
	const max = 3500
	for len(text) > max {
		cut := strings.LastIndex(text[:max], "\n")
		if cut < max/2 {
			cut = max
		}
		c.reply(strings.TrimRight(text[:cut], "\n"))
		text = strings.TrimLeft(text[cut:], "\n")
	}
	if strings.TrimSpace(text) != "" {
		c.reply(text)
	}
}

// ─────────────────────────── Comandos: grupo ───────────────────────────

// cmdGrupo abre o cierra el grupo (quién puede escribir) y bloquea o
// desbloquea la edición de su información.
func (c *msgCtx) cmdGrupo() {
	arg := strings.ToLower(strings.TrimSpace(c.args))
	if arg == "" {
		c.reply("Uso: " + c.app.findCommand("grupo").usage +
			"\n\n• *abrir* — todos pueden escribir" +
			"\n• *cerrar* — solo administradores" +
			"\n• *bloquear* — solo administradores editan la info" +
			"\n• *desbloquear* — todos editan la info")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var err error
	var done string
	switch arg {
	case "abrir", "open", "on", "todos":
		err = c.client.SetGroupAnnounce(ctx, c.chat, false)
		done = "🔓 Grupo *abierto*: todos pueden escribir."
	case "cerrar", "close", "off", "admins", "solo-admins":
		err = c.client.SetGroupAnnounce(ctx, c.chat, true)
		done = "🔒 Grupo *cerrado*: solo administradores pueden escribir."
	case "bloquear", "lock", "bloqueado":
		err = c.client.SetGroupLocked(ctx, c.chat, true)
		done = "🔐 Información del grupo *bloqueada*: solo administradores la editan."
	case "desbloquear", "unlock", "libre":
		err = c.client.SetGroupLocked(ctx, c.chat, false)
		done = "🔓 Información del grupo *desbloqueada*: todos pueden editarla."
	default:
		c.reply("Opción no válida. Usa *abrir*, *cerrar*, *bloquear* o *desbloquear*.")
		return
	}
	if err != nil {
		c.reply("❌ No pude cambiar el grupo: " + err.Error() + "\n\nRevisa que el bot sea administrador.")
		return
	}
	c.reply(done)
}

// ─────────────────────────── Comandos: toimg ───────────────────────────

// webpToPNG convierte un sticker WebP a PNG. Si es animado (o el decodificador
// de Go no lo entiende), usa ffmpeg para sacar el primer fotograma.
func webpToPNG(data []byte) ([]byte, error) {
	if img, err := webp.Decode(bytes.NewReader(data)); err == nil {
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err == nil {
			return buf.Bytes(), nil
		}
	}
	if bin, err := exec.LookPath("ffmpeg"); err == nil {
		cmd := exec.Command(bin, "-hide_banner", "-loglevel", "error", "-i", "pipe:0",
			"-frames:v", "1", "-f", "image2pipe", "-c:v", "png", "pipe:1")
		cmd.Stdin = bytes.NewReader(data)
		var out bytes.Buffer
		cmd.Stdout = &out
		if err := cmd.Run(); err == nil && out.Len() > 0 {
			return out.Bytes(), nil
		}
	}
	return nil, errors.New("no pude convertir el sticker")
}

// cmdToImg convierte en PNG el sticker citado (o el que venga con el comando).
func (c *msgCtx) cmdToImg() {
	msg := c.quotedMessage()
	if msg == nil || msg.GetStickerMessage() == nil {
		if c.evt != nil {
			msg = c.evt.Message
		}
	}
	if msg == nil || msg.GetStickerMessage() == nil {
		c.reply("🖼️ Responde a un sticker con *" + string(prefixes[0]) + "toimg* para convertirlo en imagen.")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	data, err := c.client.Download(ctx, msg.GetStickerMessage())
	if err != nil {
		c.reply("❌ No pude descargar el sticker: " + err.Error())
		return
	}

	pngData, err := webpToPNG(data)
	if err != nil {
		_ = c.sendDocumentFile(data, "sticker.webp", "Te dejo el WebP original.", "image/webp")
		return
	}
	if err := c.sendImagePNG(pngData, "🖼️ Sticker convertido"); err != nil {
		c.reply("❌ No pude enviar la imagen: " + err.Error())
	}
}

// ─────────────────────────── Comandos: rich ───────────────────────────

// richDemo es cada mensaje especial de WhatsApp que sabe mandar .rich.
type richDemo struct {
	num   int
	key   string
	name  string
	desc  string
	build func(c *msgCtx) *waE2E.Message
	// nodes añade los nodos binarios extra del stanza (biz/interactive) que
	// WhatsApp exige para los mensajes interactivos, igual que hace Baileys.
	nodes func() *[]waBinary.Node
	// fallback es el texto que se manda si WhatsApp rechaza el tipo (405 o
	// 479).
	fallback string
}

// richDemos es el catálogo de .rich: uno por cada tipo de mensaje "rico" que
// entiende WhatsApp (formatos, botones, listas, carrusel, plantillas, eventos,
// AI rich y A2UI). Se elige por número o por nombre.
var richDemos = []richDemo{
	{num: 1, key: "formatos", name: "Formatos de texto", desc: "negrita, cursiva, tachado, mono, cita y listas", build: richFormatos},
	{num: 2, key: "vista", name: "Vista previa de enlace", desc: "texto extendido con título y descripción propios", build: richVistaPrevia},
	{num: 3, key: "botones", name: "Botones de acción", desc: "NativeFlow con cta_url, cta_copy y cta_call", build: richBotones, nodes: richBizNodes,
		fallback: "🎛️ *Botones de acción* (en texto)\n\n1. Abrir: https://github.com/autoaicode/Botgo\n2. Copiar: #rich 3\n3. Llamar: +5215512345678"},
	{num: 4, key: "lista", name: "Lista de opciones", desc: "InteractiveMessage con single_select (menú)", build: richLista, nodes: richBizNodes,
		fallback: "📋 *Lista de opciones* (en texto)\n\n*Sección uno*\n• Primera fila — Descripción de la primera\n• Segunda fila — Descripción de la segunda\n\n*Sección dos*\n• Tercera fila — Descripción de la tercera\n• Cuarta fila — Descripción de la cuarta"},
	{num: 5, key: "interactivo", name: "Botones interactivos", desc: "InteractiveMessage + NativeFlow", build: richInteractivo, nodes: richBizNodes,
		fallback: "🧩 *Botones interactivos* (en texto)\n\nResponde *1* para Sí, *2* para No o *3* para Ver más."},
	{num: 6, key: "carrusel", name: "Carrusel de tarjetas", desc: "InteractiveMessage con varias tarjetas", build: richCarrusel, nodes: richBizNodes,
		fallback: "🎠 *Carrusel* (en texto)\n\n*1. Tarjeta 1* — Se desliza en horizontal.\n*2. Tarjeta 2* — Cada tarjeta puede tener su propio botón.\n*3. Tarjeta 3* — Hasta diez tarjetas por carrusel."},
	{num: 7, key: "plantilla", name: "Plantilla", desc: "TemplateMessage con título, texto, pie y botón", build: richPlantilla,
		fallback: "📄 *Plantilla* (en texto)\n\n*Título:* Plantilla\nPlantilla con título, contenido y pie, más un botón de respuesta rápida.\n\n_El TemplateMessage real solo sale desde WhatsApp Business API._"},
	{num: 8, key: "encuesta", name: "Encuesta", desc: "PollCreationMessage con 3 opciones", build: richEncuesta,
		fallback: "📊 *¿Qué tipo de mensaje te gustó más?*\n\n1. Botones\n2. Carrusel\n3. AI rich\n\n_No pude crear la encuesta nativa en este chat; responde con el número._"},
	{num: 9, key: "evento", name: "Evento", desc: "EventMessage con fecha, recordatorio e invitados", build: richEvento,
		fallback: "📅 *Reunión de prueba*\n\nEvento creado con #rich 9: WhatsApp lo muestra con fecha, recordatorio y botón de asistir.\n\n_No pude crear el evento nativo en este chat._"},
	{num: 10, key: "airich", name: "AI rich", desc: "AIRichResponseMessage con texto, código, tabla y LaTeX", build: richAIRich,
		fallback: "🤖 *AI rich* (en texto)\n\nEl formato de las respuestas de Meta AI: texto, código, tablas y fórmulas en una sola burbuja.\n\n```go\nfunc main() {\n\tfmt.Println(\"hola\")\n}\n```\n\n*Tipos*\n• Texto — sí\n• Tabla — sí\n\n_E = mc²_"},
	{num: 11, key: "a2ui", name: "A2UI / tarjeta AI", desc: "richResponse con view models (GenAI) en JSON", build: richA2UI,
		fallback: "🧱 *A2UI* (en texto)\n\nTarjeta generada con *view models*: el cliente dibuja el contenido desde un JSON.\n\n• Tipo: A2UI / GenAI\n• Origen: #rich 11\n\n_El richResponse real solo lo pinta Meta AI._"},
	{num: 12, key: "contacto", name: "Contacto", desc: "ContactMessage con la tarjeta vCard", build: richContacto},
	{num: 13, key: "ubicacion", name: "Ubicación", desc: "LocationMessage con nombre, dirección y mapa", build: richUbicacion,
		fallback: "📍 *Bogotá*\nPlaza de Bolívar, Bogotá, Colombia\nhttps://maps.google.com/?q=4.7110,-74.0721\n\n_No pude enviar la tarjeta de ubicación en este chat._"},
}

func (c *msgCtx) cmdRich() {
	arg := strings.ToLower(strings.TrimSpace(c.args))
	if arg == "" || arg == "lista" || arg == "list" || arg == "all" || arg == "help" {
		c.reply(c.richMenuText())
		return
	}
	var demo *richDemo
	for i := range richDemos {
		if strconv.Itoa(richDemos[i].num) == arg || richDemos[i].key == arg || strings.EqualFold(richDemos[i].name, arg) {
			demo = &richDemos[i]
			break
		}
	}
	if demo == nil {
		c.reply(fmt.Sprintf("❓ No existe *rich %s*.\n\n%s", arg, c.richMenuText()))
		return
	}
	c.sendRichMsg(demo, demo.build(c))
}

func (c *msgCtx) richMenuText() string {
	p := string(prefixes[0])
	var sb strings.Builder
	fmt.Fprintf(&sb, "🎨 *Rich* · mensajes especiales de WhatsApp\n\n")
	for _, d := range richDemos {
		fmt.Fprintf(&sb, "*%d*. %s — %s\n", d.num, d.name, d.desc)
	}
	fmt.Fprintf(&sb, "\nUso: %srich <número|nombre>\n", p)
	fmt.Fprintf(&sb, "Ejemplo: %srich 1   ·   %srich carrusel\n\n", p, p)
	sb.WriteString("Botones, lista, interactivo y carrusel se envían con los nodos biz que usa WhatsApp Web (como Baileys); AI rich y A2UI van como mensaje de bot. Si tu cuenta o tu versión no los acepta, te mando el mismo contenido en texto.")
	return sb.String()
}

func (c *msgCtx) sendRichMsg(demo *richDemo, msg *waE2E.Message) {
	if msg == nil || !repliableChat(c.chat) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	extra := whatsmeow.SendRequestExtra{}
	if demo.nodes != nil {
		extra.AdditionalNodes = demo.nodes()
	}
	if _, err := c.client.SendMessage(ctx, c.chat, msg, extra); err != nil {
		fmt.Printf("⚠️  %s: %v\n", demo.key, err)
		if hint := richSendHint(err.Error()); hint != "" {
			if demo.fallback != "" {
				c.reply(demo.fallback + "\n\n" + hint)
			} else {
				c.reply(hint)
			}
			return
		}
		c.reply("❌ No pude enviar el mensaje rich: " + err.Error())
	}
}

// richSendHint traduce los rechazos típicos de WhatsApp: 405 es un tipo que
// solo admite Business API y 479 una stanza inválida/no permitida.
func richSendHint(errText string) string {
	switch {
	case strings.Contains(errText, "405"):
		return "⚠️ WhatsApp rechazó este tipo (405): los botones, listas, plantillas y carruseles solo se envían desde la API oficial de WhatsApp Business, no desde una cuenta normal."
	case strings.Contains(errText, "479"):
		return "⚠️ WhatsApp rechazó el mensaje (479, stanza inválida): este formato no se puede enviar desde una cuenta normal; solo lo acepta WhatsApp Business o Meta AI."
	}
	return ""
}

func richFormatos(c *msgCtx) *waE2E.Message {
	text := strings.Join([]string{
		"🎨 *Formatos especiales de WhatsApp*",
		"",
		"*negrita*   _cursiva_   ~tachado~   ```monoespaciado```",
		"> cita con barra lateral",
		"• viñeta simple",
		"1. lista numerada",
		"`código en línea`",
		"",
		"Combinado: *negrita con _cursiva_ dentro*",
		"",
		"Todo esto es texto normal: WhatsApp lo pinta con su propio formato.",
	}, "\n")
	return &waE2E.Message{Conversation: proto.String(text)}
}

func richVistaPrevia(c *msgCtx) *waE2E.Message {
	link := "https://github.com/autoaicode/Botgo"
	text := "🔗 *Vista previa de enlace*\n\nEn vez de dejar que WhatsApp busque la web, aquí van el título y la descripción elegidos:\n" + link
	return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String(text),
		MatchedText: proto.String(link),
		Title:       proto.String("🦈 " + botName + " · bot de WhatsApp en Go"),
		Description: proto.String("Un solo main.go, sesión SQLite y actualizaciones automáticas."),
	}}
}

func richBotones(c *msgCtx) *waE2E.Message {
	btn := func(name string, params map[string]string) *waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton {
		data, _ := json.Marshal(params)
		return &waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
			Name:             proto.String(name),
			ButtonParamsJSON: proto.String(string(data)),
		}
	}
	phone := owner
	if phone == "" {
		phone = "5215512345678"
	}
	return &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		Header: &waE2E.InteractiveMessage_Header{
			Title:    proto.String("🎛️ Botones de acción"),
			Subtitle: proto.String("NativeFlow"),
		},
		Body:   &waE2E.InteractiveMessage_Body{Text: proto.String("Tres botones reales: abrir un enlace, copiar un texto y llamar.")},
		Footer: &waE2E.InteractiveMessage_Footer{Text: proto.String("🦈 " + botName + " · rich 3")},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
				Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
					btn("cta_url", map[string]string{
						"display_text": "Abrir GitHub",
						"url":          "https://github.com/autoaicode/Botgo",
						"merchant_url": "https://github.com/autoaicode/Botgo",
					}),
					btn("cta_copy", map[string]string{"display_text": "Copiar comando", "copy_code": string(prefixes[0]) + "rich 3"}),
					btn("cta_call", map[string]string{"display_text": "Llamar", "phone_number": "+" + phone}),
				},
				MessageVersion: proto.Int32(1),
			},
		},
	}}
}

func richLista(c *msgCtx) *waE2E.Message {
	row := func(id, title, desc string) map[string]string {
		return map[string]string{"id": id, "title": title, "description": desc}
	}
	params, _ := json.Marshal(map[string]any{
		"title": "Ver opciones",
		"sections": []any{
			map[string]any{"title": "Sección uno", "rows": []any{
				row("rich-row-1", "Primera fila", "Descripción de la primera"),
				row("rich-row-2", "Segunda fila", "Descripción de la segunda"),
			}},
			map[string]any{"title": "Sección dos", "rows": []any{
				row("rich-row-3", "Tercera fila", "Descripción de la tercera"),
				row("rich-row-4", "Cuarta fila", "Descripción de la cuarta"),
			}},
		},
	})
	return &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		Header: &waE2E.InteractiveMessage_Header{
			Title:    proto.String("📋 Lista de opciones"),
			Subtitle: proto.String("single_select"),
		},
		Body:   &waE2E.InteractiveMessage_Body{Text: proto.String("Un menú desplegable con dos secciones y cuatro filas.")},
		Footer: &waE2E.InteractiveMessage_Footer{Text: proto.String("🦈 " + botName + " · rich 4")},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
				Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{{
					Name:             proto.String("single_select"),
					ButtonParamsJSON: proto.String(string(params)),
				}},
				MessageVersion: proto.Int32(1),
			},
		},
	}}
}

// richQuickReply arma un botón de NativeFlow que responde con un id.
func richQuickReply(text, id string) *waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton {
	params, _ := json.Marshal(map[string]string{"display_text": text, "id": id})
	return &waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
		Name:             proto.String("quick_reply"),
		ButtonParamsJSON: proto.String(string(params)),
	}
}

func richInteractivo(c *msgCtx) *waE2E.Message {
	return &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		Header: &waE2E.InteractiveMessage_Header{
			Title:    proto.String("🧩 Botones interactivos"),
			Subtitle: proto.String("NativeFlow"),
		},
		Body:   &waE2E.InteractiveMessage_Body{Text: proto.String("Este es el formato moderno de WhatsApp: botones que devuelven un id y que el bot puede leer.")},
		Footer: &waE2E.InteractiveMessage_Footer{Text: proto.String("🦈 " + botName + " · rich 5")},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
				Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
					richQuickReply("Sí", "rich-si"),
					richQuickReply("No", "rich-no"),
					richQuickReply("Ver más", "rich-mas"),
				},
				MessageVersion: proto.Int32(1),
			},
		},
	}}
}

func richCarrusel(c *msgCtx) *waE2E.Message {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	defs := []struct{ title, text, id string }{
		{"Tarjeta 1", "Se desliza en horizontal.", "rich-card-1"},
		{"Tarjeta 2", "Cada tarjeta puede tener su propio botón.", "rich-card-2"},
		{"Tarjeta 3", "Hasta diez tarjetas por carrusel.", "rich-card-3"},
	}
	cards := make([]*waE2E.InteractiveMessage, 0, len(defs))
	for i, d := range defs {
		img, err := c.richCardImage(ctx, i)
		if err != nil {
			c.reply("❌ No pude preparar las miniaturas del carrusel: " + err.Error())
			return nil
		}
		cards = append(cards, richCarouselCard(d.title, d.text, d.id, img))
	}
	return &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		Header: &waE2E.InteractiveMessage_Header{HasMediaAttachment: proto.Bool(false)},
		Body:   &waE2E.InteractiveMessage_Body{Text: proto.String("Desliza las tarjetas para ver cada opción.")},
		Footer: &waE2E.InteractiveMessage_Footer{Text: proto.String("🦈 " + botName + " · rich 6")},
		InteractiveMessage: &waE2E.InteractiveMessage_CarouselMessage_{
			CarouselMessage: &waE2E.InteractiveMessage_CarouselMessage{
				Cards:            cards,
				MessageVersion:   proto.Int32(1),
				CarouselCardType: waE2E.InteractiveMessage_CarouselMessage_HSCROLL_CARDS.Enum(),
			},
		},
	}}
}

// richCarouselCard arma una tarjeta con la imagen ya subida en el header.
func richCarouselCard(title, text, id string, img *waE2E.ImageMessage) *waE2E.InteractiveMessage {
	return &waE2E.InteractiveMessage{
		Header: &waE2E.InteractiveMessage_Header{
			Title:              proto.String(title),
			Subtitle:           proto.String("Tarjeta"),
			HasMediaAttachment: proto.Bool(true),
			Media:              &waE2E.InteractiveMessage_Header_ImageMessage{ImageMessage: img},
		},
		Body:   &waE2E.InteractiveMessage_Body{Text: proto.String(text)},
		Footer: &waE2E.InteractiveMessage_Footer{Text: proto.String(title)},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
				Buttons:           []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{richQuickReply("Abrir", id)},
				MessageParamsJSON: proto.String("{}"),
				MessageVersion:    proto.Int32(1),
			},
		},
	}
}

// richCardImage genera una miniatura distinta por tarjeta, la sube a los
// servidores de WhatsApp y devuelve el ImageMessage que exige el header del
// carrusel (Baileys no acepta tarjetas sin imagen ni vídeo).
func (c *msgCtx) richCardImage(ctx context.Context, index int) (*waE2E.ImageMessage, error) {
	if c.client == nil {
		return nil, errors.New("cliente no disponible")
	}
	full, thumb := richCardJPEG(index)
	resp, err := c.client.Upload(ctx, full, whatsmeow.MediaImage)
	if err != nil {
		return nil, err
	}
	return &waE2E.ImageMessage{
		URL:               proto.String(resp.URL),
		DirectPath:        proto.String(resp.DirectPath),
		Mimetype:          proto.String("image/jpeg"),
		FileSHA256:        resp.FileSHA256,
		FileEncSHA256:     resp.FileEncSHA256,
		FileLength:        proto.Uint64(resp.FileLength),
		MediaKey:          resp.MediaKey,
		MediaKeyTimestamp: proto.Int64(time.Now().Unix()),
		Width:             proto.Uint32(640),
		Height:            proto.Uint32(360),
		JPEGThumbnail:     thumb,
	}, nil
}

// richCardJPEG pinta una tarjeta con degradado y una banda diagonal, y devuelve
// el JPEG completo y otro pequeño para la vista previa.
func richCardJPEG(index int) (full, thumb []byte) {
	palettes := [][2][3]int{
		{{16, 120, 160}, {32, 200, 120}},
		{{92, 40, 170}, {230, 80, 150}},
		{{220, 100, 30}, {250, 200, 50}},
	}
	p := palettes[index%len(palettes)]
	const w, h = 640, 360
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			t := float64(x) / float64(w)
			v := float64(y) / float64(h)
			r := float64(p[0][0]) + (float64(p[1][0])-float64(p[0][0]))*t
			g := float64(p[0][1]) + (float64(p[1][1])-float64(p[0][1]))*t
			b := float64(p[0][2]) + (float64(p[1][2])-float64(p[0][2]))*t
			shade := 0.82 + 0.18*(1-math.Abs(v-0.5)*2)
			r, g, b = r*shade, g*shade, b*shade
			if (x+y)%180 < 26 {
				r, g, b = r+40, g+40, b+40
			}
			img.SetRGBA(x, y, color.RGBA{uint8(hudClampF(r)), uint8(hudClampF(g)), uint8(hudClampF(b)), 255})
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 86})
	full = buf.Bytes()

	timg := image.NewRGBA(image.Rect(0, 0, 64, 36))
	draw.ApproxBiLinear.Scale(timg, timg.Bounds(), img, img.Bounds(), draw.Src, nil)
	var tbuf bytes.Buffer
	_ = jpeg.Encode(&tbuf, timg, &jpeg.Options{Quality: 70})
	return full, tbuf.Bytes()
}

func hudClampF(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return v
}

func richPlantilla(c *msgCtx) *waE2E.Message {
	hsm := func(text string) *waE2E.HighlyStructuredMessage {
		return &waE2E.HighlyStructuredMessage{
			Namespace:       proto.String("botgo"),
			ElementName:     proto.String("rich"),
			Params:          []string{text},
			FallbackLg:      proto.String("es"),
			FallbackLc:      proto.String("ES"),
			DeterministicLg: proto.String("es"),
			DeterministicLc: proto.String("ES"),
		}
	}
	title := &waE2E.TemplateMessage_FourRowTemplate_HighlyStructuredMessage{HighlyStructuredMessage: hsm("📄 Plantilla")}
	button := &waE2E.TemplateButton{
		Index: proto.Uint32(0),
		Button: &waE2E.TemplateButton_QuickReplyButton_{
			QuickReplyButton: &waE2E.TemplateButton_QuickReplyButton{
				DisplayText: hsm("Responder"),
				ID:          proto.String("rich-tpl-1"),
			},
		},
	}
	return &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
		Format: &waE2E.TemplateMessage_FourRowTemplate_{
			FourRowTemplate: &waE2E.TemplateMessage_FourRowTemplate{
				Title:   title,
				Content: hsm("Plantilla con título, contenido y pie, más un botón de respuesta rápida."),
				Footer:  hsm("🦈 " + botName + " · rich 7"),
				Buttons: []*waE2E.TemplateButton{button},
			},
		},
		TemplateID: proto.String("botgo-rich"),
	}}
}

func richEncuesta(c *msgCtx) *waE2E.Message {
	return c.client.BuildPollCreation("¿Qué tipo de mensaje te gustó más?", []string{"Botones", "Carrusel", "AI rich"}, 1)
}

func richEvento(c *msgCtx) *waE2E.Message {
	start := time.Now().Add(24 * time.Hour).Truncate(time.Hour)
	end := start.Add(time.Hour)
	return &waE2E.Message{EventMessage: &waE2E.EventMessage{
		Name:               proto.String("Reunión de prueba"),
		Description:        proto.String("Evento creado con #rich 9. WhatsApp lo muestra con fecha, recordatorio y botón de asistir."),
		StartTime:          proto.Int64(start.UnixMilli()),
		EndTime:            proto.Int64(end.UnixMilli()),
		ExtraGuestsAllowed: proto.Bool(true),
		HasReminder:        proto.Bool(true),
		ReminderOffsetSec:  proto.Int64(600),
		IsCanceled:         proto.Bool(false),
	}}
}

// richBizNodes arma el nodo <biz> que WhatsApp Web (y Baileys) añade al stanza
// de botones, listas e interactivos. Sin él el servidor contesta 405 o 479.
func richBizNodes() *[]waBinary.Node {
	ts := strconv.FormatInt(time.Now().Unix()-77980457, 10)
	nodes := []waBinary.Node{{
		Tag: "biz",
		Attrs: waBinary.Attrs{
			"actual_actors":   "2",
			"host_storage":    "2",
			"privacy_mode_ts": ts,
		},
		Content: []waBinary.Node{
			{Tag: "engagement", Attrs: waBinary.Attrs{
				"customer_service_state": "open",
				"conversation_state":     "open",
			}},
			{
				Tag:   "interactive",
				Attrs: waBinary.Attrs{"type": "native_flow", "v": "1"},
				Content: []waBinary.Node{{
					Tag:   "native_flow",
					Attrs: waBinary.Attrs{"v": "9", "name": "mixed"},
				}},
			},
		},
	}}
	return &nodes
}

// richViewText, richViewCode y richViewTable arman los view models GenAI que
// van dentro del unifiedResponse, con la misma forma que usa Baileys.
func richViewText(text string) map[string]any {
	return map[string]any{"view_model": map[string]any{
		"__typename": "GenAISingleLayoutViewModel",
		"primitive": map[string]any{
			"__typename": "GenAIMarkdownTextUXPrimitive",
			"text":       text,
		},
	}}
}

func richViewCode(language string, blocks []any) map[string]any {
	return map[string]any{"view_model": map[string]any{
		"__typename": "GenAISingleLayoutViewModel",
		"primitive": map[string]any{
			"__typename":  "GenAICodeUXPrimitive",
			"language":    language,
			"code_blocks": blocks,
		},
	}}
}

func richViewTable(rows []any) map[string]any {
	return map[string]any{"view_model": map[string]any{
		"__typename": "GenAISingleLayoutViewModel",
		"primitive": map[string]any{
			"__typename": "GenATableUXPrimitive",
			"rows":       rows,
		},
	}}
}

// richUnified arma el unifiedResponse: base64 del JSON con response_id y las
// secciones, igual que la fork de Baileys.
func richUnified(sections []any) *waAICommon.AIRichResponseUnifiedResponse {
	return richUnifiedScreens(sections, nil)
}

// richUnifiedScreens es richUnified con pantallas en vivo: el mismo JSON base64
// del unifiedResponse, más embedded_screens (el reloj de .hora).
func richUnifiedScreens(sections, screens []any) *waAICommon.AIRichResponseUnifiedResponse {
	payload := map[string]any{
		"response_id": "botgo-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		"sections":    sections,
	}
	if len(screens) > 0 {
		payload["embedded_screens"] = screens
	}
	data, _ := json.Marshal(payload)
	return &waAICommon.AIRichResponseUnifiedResponse{Data: []byte(base64.StdEncoding.EncodeToString(data))}
}

// richBotMessage envuelve un richResponseMessage como mensaje de bot, que es
// como lo manda Meta AI (y la fork de Baileys): botForwardedMessage + metadata.
func richBotMessage(inner *waE2E.AIRichResponseMessage) *waE2E.Message {
	inner.ContextInfo = &waE2E.ContextInfo{
		ForwardingScore: proto.Uint32(1),
		IsForwarded:     proto.Bool(true),
		ForwardedAiBotMessageInfo: &waAICommon.ForwardedAIBotMessageInfo{
			BotName: proto.String(botName),
			BotJID:  proto.String("0@bot"),
		},
		ForwardOrigin: waE2E.ContextInfo_META_AI.Enum(),
	}
	return &waE2E.Message{
		MessageContextInfo: &waE2E.MessageContextInfo{
			DeviceListMetadata:        &waE2E.DeviceListMetadata{},
			DeviceListMetadataVersion: proto.Int32(2),
			BotMetadata: &waAICommon.BotMetadata{
				MessageDisclaimerText:       proto.String("🦈 " + botName + " · respuesta AI"),
				RichResponseSourcesMetadata: &waAICommon.BotSourcesMetadata{},
			},
		},
		BotForwardedMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{RichResponseMessage: inner},
		},
	}
}

func richAIRich(c *msgCtx) *waE2E.Message {
	text := &waAICommonDeprecated.AIRichResponseSubMessage{
		MessageType: waAICommonDeprecated.AIRichResponseSubMessageType_AI_RICH_RESPONSE_TEXT.Enum(),
		MessageText: proto.String("**AI rich** es el formato de las respuestas de Meta AI: texto, código, tablas y fórmulas en una sola burbuja."),
	}
	code := &waAICommonDeprecated.AIRichResponseSubMessage{
		MessageType: waAICommonDeprecated.AIRichResponseSubMessageType_AI_RICH_RESPONSE_CODE.Enum(),
		CodeMetadata: &waAICommonDeprecated.AIRichResponseCodeMetadata{
			CodeLanguage: proto.String("go"),
			CodeBlocks: []*waAICommonDeprecated.AIRichResponseCodeMetadata_AIRichResponseCodeBlock{
				{HighlightType: waAICommonDeprecated.AIRichResponseCodeMetadata_AI_RICH_RESPONSE_CODE_HIGHLIGHT_KEYWORD.Enum(), CodeContent: proto.String("func main() {")},
				{HighlightType: waAICommonDeprecated.AIRichResponseCodeMetadata_AI_RICH_RESPONSE_CODE_HIGHLIGHT_DEFAULT.Enum(), CodeContent: proto.String("\tfmt.Println(\"hola\")")},
				{HighlightType: waAICommonDeprecated.AIRichResponseCodeMetadata_AI_RICH_RESPONSE_CODE_HIGHLIGHT_KEYWORD.Enum(), CodeContent: proto.String("}")},
			},
		},
	}
	table := &waAICommonDeprecated.AIRichResponseSubMessage{
		MessageType: waAICommonDeprecated.AIRichResponseSubMessageType_AI_RICH_RESPONSE_TABLE.Enum(),
		TableMetadata: &waAICommonDeprecated.AIRichResponseTableMetadata{
			Title: proto.String("Tipos"),
			Rows: []*waAICommonDeprecated.AIRichResponseTableMetadata_AIRichResponseTableRow{
				{Items: []string{"Tipo", "Soporte"}, IsHeading: proto.Bool(true)},
				{Items: []string{"Texto", "Sí"}},
				{Items: []string{"Tabla", "Sí"}},
			},
		},
	}
	latex := &waAICommonDeprecated.AIRichResponseSubMessage{
		MessageType: waAICommonDeprecated.AIRichResponseSubMessageType_AI_RICH_RESPONSE_LATEX.Enum(),
		LatexMetadata: &waAICommonDeprecated.AIRichResponseLatexMetadata{
			Text: proto.String("E = mc²"),
			Expressions: []*waAICommonDeprecated.AIRichResponseLatexMetadata_AIRichResponseLatexExpression{
				{LatexExpression: proto.String("E = mc^2")},
			},
		},
	}
	sections := []any{
		richViewText("**AI rich** es el formato de las respuestas de Meta AI: texto, código, tablas y fórmulas en una sola burbuja."),
		richViewCode("go", []any{
			map[string]any{"content": "func main() {", "type": "KEYWORD"},
			map[string]any{"content": "\tfmt.Println(\"hola\")", "type": "DEFAULT"},
			map[string]any{"content": "}", "type": "KEYWORD"},
		}),
		richViewTable([]any{
			map[string]any{"is_header": true, "cells": []string{"Tipo", "Soporte"}},
			map[string]any{"is_header": false, "cells": []string{"Texto", "Sí"}},
			map[string]any{"is_header": false, "cells": []string{"Tabla", "Sí"}},
		}),
		richViewText("E = mc²"),
	}
	return richBotMessage(&waE2E.AIRichResponseMessage{
		MessageType:     waAICommonDeprecated.AIRichResponseMessageType_AI_RICH_RESPONSE_TYPE_STANDARD.Enum(),
		Submessages:     []*waAICommonDeprecated.AIRichResponseSubMessage{text, code, table, latex},
		UnifiedResponse: richUnified(sections),
	})
}

// richA2UI manda las dos caras del richResponse de Meta AI: los submessages y
// el JSON de view models (A2UI) en base64 dentro del unifiedResponse.
func richA2UI(c *msgCtx) *waE2E.Message {
	sections := []any{
		richViewText("## A2UI\nTarjeta generada con **view models**: el cliente dibuja el contenido desde este JSON."),
		richViewTable([]any{
			map[string]any{"is_header": true, "cells": []string{"Campo", "Valor"}},
			map[string]any{"is_header": false, "cells": []string{"Tipo", "A2UI / GenAI"}},
			map[string]any{"is_header": false, "cells": []string{"Origen", "#rich 11"}},
		}),
	}
	text := &waAICommonDeprecated.AIRichResponseSubMessage{
		MessageType: waAICommonDeprecated.AIRichResponseSubMessageType_AI_RICH_RESPONSE_TEXT.Enum(),
		MessageText: proto.String("## A2UI\nTarjeta generada con **view models**: el cliente dibuja el contenido desde este JSON."),
	}
	table := &waAICommonDeprecated.AIRichResponseSubMessage{
		MessageType: waAICommonDeprecated.AIRichResponseSubMessageType_AI_RICH_RESPONSE_TABLE.Enum(),
		TableMetadata: &waAICommonDeprecated.AIRichResponseTableMetadata{
			Title: proto.String("A2UI"),
			Rows: []*waAICommonDeprecated.AIRichResponseTableMetadata_AIRichResponseTableRow{
				{Items: []string{"Campo", "Valor"}, IsHeading: proto.Bool(true)},
				{Items: []string{"Tipo", "A2UI / GenAI"}},
				{Items: []string{"Origen", "#rich 11"}},
			},
		},
	}
	return richBotMessage(&waE2E.AIRichResponseMessage{
		MessageType:     waAICommonDeprecated.AIRichResponseMessageType_AI_RICH_RESPONSE_TYPE_STANDARD.Enum(),
		Submessages:     []*waAICommonDeprecated.AIRichResponseSubMessage{text, table},
		UnifiedResponse: richUnified(sections),
	})
}

func richContacto(c *msgCtx) *waE2E.Message {
	name := botName
	phone := ""
	if c.client != nil && c.client.Store != nil && c.client.Store.ID != nil {
		phone = c.client.Store.ID.User
	}
	vcard := strings.Join([]string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"FN:" + name,
		"ORG:" + name,
		"TEL;type=CELL;type=VOICE;waid=" + phone + ":+" + phone,
		"END:VCARD",
	}, "\n")
	return &waE2E.Message{ContactMessage: &waE2E.ContactMessage{
		DisplayName: proto.String(name),
		Vcard:       proto.String(vcard),
	}}
}

func richUbicacion(c *msgCtx) *waE2E.Message {
	return &waE2E.Message{LocationMessage: &waE2E.LocationMessage{
		DegreesLatitude:  proto.Float64(4.7110),
		DegreesLongitude: proto.Float64(-74.0721),
		Name:             proto.String("Bogotá"),
		Address:          proto.String("Plaza de Bolívar, Bogotá, Colombia"),
		URL:              proto.String("https://maps.google.com/?q=4.7110,-74.0721"),
		IsLive:           proto.Bool(false),
		Comment:          proto.String("Ubicación enviada con #rich 13"),
	}}
}

// ─────────────────────────── Comandos: hora ───────────────────────────

// horaTimezones traduce el país o la ciudad que escribe el usuario a una zona
// IANA. Es el mismo mapa del bot de Baileys, con las ciudades más buscadas.
var horaTimezones = map[string]string{
	"colombia": "America/Bogota", "bogota": "America/Bogota", "bogotá": "America/Bogota",
	"mexico": "America/Mexico_City", "mexico city": "America/Mexico_City", "ciudad de mexico": "America/Mexico_City", "ciudad de méxico": "America/Mexico_City", "cdmx": "America/Mexico_City", "guadalajara": "America/Mexico_City", "monterrey": "America/Mexico_City",
	"argentina": "America/Argentina/Buenos_Aires", "buenos aires": "America/Argentina/Buenos_Aires",
	"chile": "America/Santiago", "santiago": "America/Santiago",
	"peru": "America/Lima", "perú": "America/Lima", "lima": "America/Lima",
	"venezuela": "America/Caracas", "caracas": "America/Caracas",
	"ecuador": "America/Guayaquil", "quito": "America/Guayaquil", "guayaquil": "America/Guayaquil",
	"bolivia": "America/La_Paz", "la paz": "America/La_Paz", "santa cruz": "America/La_Paz",
	"paraguay": "America/Asuncion", "asuncion": "America/Asuncion", "asunción": "America/Asuncion",
	"uruguay": "America/Montevideo", "montevideo": "America/Montevideo",
	"brasil": "America/Sao_Paulo", "brazil": "America/Sao_Paulo", "sao paulo": "America/Sao_Paulo", "rio de janeiro": "America/Sao_Paulo", "brasilia": "America/Sao_Paulo",
	"españa": "Europe/Madrid", "espana": "Europe/Madrid", "spain": "Europe/Madrid", "madrid": "Europe/Madrid", "barcelona": "Europe/Madrid",
	"francia": "Europe/Paris", "france": "Europe/Paris", "paris": "Europe/Paris",
	"alemania": "Europe/Berlin", "germany": "Europe/Berlin", "berlin": "Europe/Berlin", "berlín": "Europe/Berlin", "munich": "Europe/Berlin",
	"italia": "Europe/Rome", "italy": "Europe/Rome", "roma": "Europe/Rome", "milan": "Europe/Rome",
	"inglaterra": "Europe/London", "england": "Europe/London", "londres": "Europe/London", "london": "Europe/London", "reino unido": "Europe/London", "uk": "Europe/London",
	"portugal": "Europe/Lisbon", "lisboa": "Europe/Lisbon", "lisbon": "Europe/Lisbon",
	"japon": "Asia/Tokyo", "japón": "Asia/Tokyo", "japan": "Asia/Tokyo", "tokyo": "Asia/Tokyo", "tokio": "Asia/Tokyo", "osaka": "Asia/Tokyo",
	"china": "Asia/Shanghai", "pekin": "Asia/Shanghai", "pekín": "Asia/Shanghai", "beijing": "Asia/Shanghai", "shanghai": "Asia/Shanghai", "hong kong": "Asia/Hong_Kong",
	"corea": "Asia/Seoul", "corea del sur": "Asia/Seoul", "seul": "Asia/Seoul", "seúl": "Asia/Seoul", "seoul": "Asia/Seoul",
	"estados unidos": "America/New_York", "usa": "America/New_York", "new york": "America/New_York", "los angeles": "America/Los_Angeles", "chicago": "America/Chicago",
	"canada": "America/Toronto", "canadá": "America/Toronto", "toronto": "America/Toronto", "vancouver": "America/Vancouver",
	"india": "Asia/Kolkata", "mumbai": "Asia/Kolkata", "nueva delhi": "Asia/Kolkata",
	"australia": "Australia/Sydney", "sydney": "Australia/Sydney", "melbourne": "Australia/Melbourne",
	"nueva zelanda": "Pacific/Auckland", "new zealand": "Pacific/Auckland", "auckland": "Pacific/Auckland",
}

// horaPlaceNames escribe los lugares como se ven en la tarjeta: cada palabra en
// mayúscula y con las tildes que el usuario suele omitir al escribir.
var horaPlaceNames = map[string]string{
	"colombia": "Colombia", "bogota": "Bogotá", "bogotá": "Bogotá",
	"mexico": "México", "méxico": "México", "mexico city": "Ciudad de México",
	"ciudad de mexico": "Ciudad de México", "ciudad de méxico": "Ciudad de México",
	"cdmx": "CDMX", "guadalajara": "Guadalajara", "monterrey": "Monterrey",
	"argentina": "Argentina", "buenos aires": "Buenos Aires",
	"chile": "Chile", "santiago": "Santiago",
	"peru": "Perú", "perú": "Perú", "lima": "Lima",
	"venezuela": "Venezuela", "caracas": "Caracas",
	"ecuador": "Ecuador", "quito": "Quito", "guayaquil": "Guayaquil",
	"bolivia": "Bolivia", "la paz": "La Paz", "santa cruz": "Santa Cruz",
	"paraguay": "Paraguay", "asuncion": "Asunción", "asunción": "Asunción",
	"uruguay": "Uruguay", "montevideo": "Montevideo",
	"brasil": "Brasil", "brazil": "Brasil", "sao paulo": "São Paulo",
	"rio de janeiro": "Río de Janeiro", "brasilia": "Brasilia",
	"españa": "España", "espana": "España", "spain": "España",
	"madrid": "Madrid", "barcelona": "Barcelona",
	"francia": "Francia", "france": "Francia", "paris": "París", "parís": "París",
	"alemania": "Alemania", "germany": "Alemania", "berlin": "Berlín", "berlín": "Berlín", "munich": "Múnich",
	"italia": "Italia", "italy": "Italia", "roma": "Roma", "milan": "Milán",
	"inglaterra": "Inglaterra", "england": "Inglaterra", "londres": "Londres", "london": "Londres",
	"reino unido": "Reino Unido", "uk": "Reino Unido",
	"portugal": "Portugal", "lisboa": "Lisboa", "lisbon": "Lisboa",
	"japon": "Japón", "japón": "Japón", "japan": "Japón", "tokyo": "Tokio", "tokio": "Tokio", "osaka": "Osaka",
	"china": "China", "pekin": "Pekín", "pekín": "Pekín", "beijing": "Pekín", "shanghai": "Shanghái", "hong kong": "Hong Kong",
	"corea": "Corea del Sur", "corea del sur": "Corea del Sur", "seul": "Seúl", "seúl": "Seúl", "seoul": "Seúl",
	"estados unidos": "Estados Unidos", "usa": "Estados Unidos", "new york": "Nueva York",
	"los angeles": "Los Ángeles", "chicago": "Chicago",
	"canada": "Canadá", "canadá": "Canadá", "toronto": "Toronto", "vancouver": "Vancouver",
	"india": "India", "mumbai": "Mumbai", "nueva delhi": "Nueva Delhi",
	"australia": "Australia", "sydney": "Sídney", "melbourne": "Melbourne",
	"nueva zelanda": "Nueva Zelanda", "new zealand": "Nueva Zelanda", "auckland": "Auckland",
}

// horaPlaceName devuelve el nombre bonito del lugar. Si no está en la lista,
// capitaliza cada palabra y deja en minúscula las partículas (de, del, la...).
func horaPlaceName(query string) string {
	if name, ok := horaPlaceNames[query]; ok {
		return name
	}
	palabras := strings.Fields(query)
	for i, p := range palabras {
		if i > 0 && horaPlaceParticle(p) {
			continue
		}
		if r := []rune(p); len(r) > 0 {
			palabras[i] = strings.ToUpper(string(r[:1])) + string(r[1:])
		}
	}
	return strings.Join(palabras, " ")
}

// horaPlaceParticle son las palabras que van en minúscula dentro de un nombre.
func horaPlaceParticle(p string) bool {
	switch p {
	case "de", "del", "la", "las", "los", "y", "el":
		return true
	}
	return false
}

// horaView es lo que necesita la tarjeta: la zona ("auto" usa la del
// dispositivo), la etiqueta que se muestra y el instante ya convertido.
type horaView struct {
	tz    string
	label string
	name  string
	at    time.Time
}

// horaSafeName deja solo letras, números, espacios y guiones: el nombre del
// lugar se escribe dentro de la tarjeta.
func horaSafeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '-' || r == '_' || r == '.' || r == '\'' {
			b.WriteRune(r)
		}
		if b.Len() >= 48 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// horaTimezone busca la zona: primero la clave exacta y después por
// coincidencia parcial ("mexico city" o "ciudad de mexico").
func horaTimezone(query string) (string, bool) {
	if tz, ok := horaTimezones[query]; ok {
		return tz, true
	}
	keys := make([]string, 0, len(horaTimezones))
	for k := range horaTimezones {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.Contains(k, query) || (len(k) >= 4 && strings.Contains(query, k)) {
			return horaTimezones[k], true
		}
	}
	return "", false
}

// horaNow resuelve el argumento de .hora. Sin argumento usa la zona del
// dispositivo ("auto"); con argumento busca la zona y, si no existe, contesta
// con ejemplos.
func (c *msgCtx) horaNow() (horaView, bool) {
	query := horaSafeName(strings.ToLower(strings.TrimSpace(c.args)))
	now := time.Now()
	if query == "" {
		loc := now.Location()
		label := loc.String()
		if label == "" || label == "Local" {
			label = "hora local del dispositivo"
		}
		return horaView{tz: "auto", label: label, name: "Local", at: now.In(loc)}, true
	}
	tz, ok := horaTimezone(query)
	if !ok {
		c.reply("❌ No encontré zona horaria para: *" + query + "*\n\n" +
			"Prueba con un país o una ciudad: colombia, mexico, argentina, chile, peru, españa, japon, estados unidos...")
		return horaView{}, false
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		c.reply("❌ No pude cargar la zona *" + tz + "*: " + err.Error())
		return horaView{}, false
	}
	return horaView{tz: tz, label: tz, name: horaPlaceName(query), at: now.In(loc)}, true
}

// horaFechaES es la fecha larga en español (domingo, 7 de diciembre de 2026).
func horaFechaES(t time.Time) string {
	dias := [...]string{"domingo", "lunes", "martes", "miércoles", "jueves", "viernes", "sábado"}
	meses := [...]string{"enero", "febrero", "marzo", "abril", "mayo", "junio", "julio", "agosto", "septiembre", "octubre", "noviembre", "diciembre"}
	return fmt.Sprintf("%s, %d de %s de %d", dias[int(t.Weekday())], t.Day(), meses[int(t.Month())-1], t.Year())
}

// horaFallback es el mismo reloj en texto, para cuando el cliente no dibuja la
// pantalla o WhatsApp rechaza el tipo.
func horaFallback(v horaView) string {
	return "🕐 *Reloj*\n\n" +
		"*" + v.name + "* · " + v.label + "\n" +
		"*" + v.at.Format("15:04:05") + "*\n" +
		horaFechaES(v.at) + "\n" +
		"UTC" + v.at.Format("-07:00")
}

// ── Tarjeta del reloj: .hora manda una imagen PNG, que WhatsApp dibuja en
// todos los clientes (los richResponse de bot con embedded_screens quedaban
// como texto plano y con una burbuja rica vacía).

const (
	horaCardW  = 1200
	horaCardH  = 760
	horaCardSS = 2
)

var (
	horaFontsOnce sync.Once
	horaFontBold  *opentype.Font
	horaFontReg   *opentype.Font
	horaFontsErr  error
)

// horaFace devuelve la fuente Go (embebida en el binario) al tamaño pedido.
func horaFace(size float64, bold bool) (font.Face, error) {
	horaFontsOnce.Do(func() {
		if horaFontBold, horaFontsErr = opentype.Parse(gobold.TTF); horaFontsErr != nil {
			return
		}
		horaFontReg, horaFontsErr = opentype.Parse(goregular.TTF)
	})
	if horaFontsErr != nil {
		return nil, horaFontsErr
	}
	f := horaFontReg
	if bold {
		f = horaFontBold
	}
	return opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
}

func horaColor(r, g, b uint8, a float64) color.RGBA {
	if a < 0 {
		a = 0
	}
	if a > 1 {
		a = 1
	}
	return color.RGBA{R: r, G: g, B: b, A: uint8(math.Round(a * 255))}
}

func horaMix(a, b color.RGBA, t float64) color.RGBA {
	if t < 0 {
		t = 0
	}
	if t > 1 {
		t = 1
	}
	mix := func(x, y uint8) uint8 {
		return uint8(math.Round(float64(x) + (float64(y)-float64(x))*t))
	}
	return color.RGBA{R: mix(a.R, b.R), G: mix(a.G, b.G), B: mix(a.B, b.B), A: mix(a.A, b.A)}
}

func horaBlend(img *image.RGBA, x, y int, c color.RGBA) {
	if !image.Pt(x, y).In(img.Rect) || c.A == 0 {
		return
	}
	if c.A == 255 {
		img.SetRGBA(x, y, c)
		return
	}
	d := img.RGBAAt(x, y)
	sa := float64(c.A) / 255
	img.SetRGBA(x, y, color.RGBA{
		R: uint8(float64(c.R)*sa + float64(d.R)*(1-sa)),
		G: uint8(float64(c.G)*sa + float64(d.G)*(1-sa)),
		B: uint8(float64(c.B)*sa + float64(d.B)*(1-sa)),
		A: 255,
	})
}

// horaCanvas dibuja con coordenadas de la tarjeta (1200×760); por dentro trabaja
// al doble y horaCardPNG reduce con CatmullRom, que deja los bordes suaves.
type horaCanvas struct {
	img *image.RGBA
	ss  float64
}

func (cv *horaCanvas) fillRound(x0, y0, x1, y1, r float64, c color.RGBA) {
	x0, y0, x1, y1, r = x0*cv.ss, y0*cv.ss, x1*cv.ss, y1*cv.ss, r*cv.ss
	if r > (x1-x0)/2 {
		r = (x1 - x0) / 2
	}
	if r > (y1-y0)/2 {
		r = (y1 - y0) / 2
	}
	for y := int(math.Floor(y0)); y < int(math.Ceil(y1)); y++ {
		py := float64(y) + 0.5
		if py < y0 || py > y1 {
			continue
		}
		for x := int(math.Floor(x0)); x < int(math.Ceil(x1)); x++ {
			px := float64(x) + 0.5
			if px < x0 || px > x1 {
				continue
			}
			dx := math.Max(math.Max(x0+r-px, px-(x1-r)), 0)
			dy := math.Max(math.Max(y0+r-py, py-(y1-r)), 0)
			if dx*dx+dy*dy <= r*r {
				horaBlend(cv.img, x, y, c)
			}
		}
	}
}

func (cv *horaCanvas) fillCircle(cx, cy, r float64, c color.RGBA) {
	cx, cy, r = cx*cv.ss, cy*cv.ss, r*cv.ss
	for y := int(math.Floor(cy - r)); y < int(math.Ceil(cy+r)); y++ {
		py := float64(y) + 0.5
		for x := int(math.Floor(cx - r)); x < int(math.Ceil(cx+r)); x++ {
			px := float64(x) + 0.5
			dx, dy := px-cx, py-cy
			if dx*dx+dy*dy <= r*r {
				horaBlend(cv.img, x, y, c)
			}
		}
	}
}

// ring dibuja el anillo de segundos: empieza arriba y avanza en sentido horario
// hasta la fracción indicada (0..1), con color mezclado de desde a hasta.
func (cv *horaCanvas) ring(cx, cy, r, ancho, frac float64, desde, hasta color.RGBA) {
	if frac <= 0 {
		return
	}
	if frac > 1 {
		frac = 1
	}
	cx, cy, r, ancho = cx*cv.ss, cy*cv.ss, r*cv.ss, ancho*cv.ss
	ext := r + ancho/2 + 1
	for y := int(math.Floor(cy - ext)); y < int(math.Ceil(cy+ext)); y++ {
		py := float64(y) + 0.5
		for x := int(math.Floor(cx - ext)); x < int(math.Ceil(cx+ext)); x++ {
			px := float64(x) + 0.5
			dx, dy := px-cx, py-cy
			if math.Abs(math.Hypot(dx, dy)-r) > ancho/2 {
				continue
			}
			t := math.Atan2(dx, -dy) / (2 * math.Pi)
			if t < 0 {
				t++
			}
			if t > frac {
				continue
			}
			horaBlend(cv.img, x, y, horaMix(desde, hasta, t))
		}
	}
}

func (cv *horaCanvas) textWidth(s string, face font.Face, spacing float64) float64 {
	total, n := 0.0, 0
	for _, r := range s {
		// MeasureString va en 26.6 (1/64 de píxel).
		total += float64(font.MeasureString(face, string(r))) / 64
		n++
	}
	if n > 1 {
		total += spacing * cv.ss * float64(n-1)
	}
	return total / cv.ss
}

// text escribe con alineación 0 izquierda, 1 centro y 2 derecha; baseline va en
// coordenadas de la tarjeta.
func (cv *horaCanvas) text(s string, x, baseline, spacing float64, align int, face font.Face, c color.RGBA) {
	w := cv.textWidth(s, face, spacing)
	lx := x
	switch align {
	case 1:
		lx = x - w/2
	case 2:
		lx = x - w
	}
	// NRGBA porque los colores de la tarjeta llevan alfa directo: RGBA es
	// alfa-premultiplicado y con alfa parcial los canales salían cambiados.
	tinta := color.NRGBA{R: c.R, G: c.G, B: c.B, A: c.A}
	d := &font.Drawer{Dst: cv.img, Src: image.NewUniform(tinta), Face: face}
	pen := lx * cv.ss
	for _, r := range s {
		rs := string(r)
		d.Dot = fixed.P(int(math.Round(pen)), int(math.Round(baseline*cv.ss)))
		d.DrawString(rs)
		pen += float64(font.MeasureString(face, rs))/64 + spacing*cv.ss
	}
}

func horaCardBackground(img *image.RGBA) {
	b := img.Bounds()
	arriba := color.RGBA{R: 0x07, G: 0x1a, B: 0x26, A: 0xff}
	profundo := color.RGBA{R: 0x02, G: 0x08, B: 0x0d, A: 0xff}
	brillo := color.RGBA{R: 0x14, G: 0x4d, B: 0x63, A: 0xff}
	w, h := float64(b.Dx()), float64(b.Dy())
	for y := b.Min.Y; y < b.Max.Y; y++ {
		base := horaMix(arriba, profundo, float64(y-b.Min.Y)/h)
		dy := (float64(y) - 0.02*h) / (0.85 * h)
		for x := b.Min.X; x < b.Max.X; x++ {
			dx := (float64(x) - 0.25*w) / (0.62 * w)
			g := math.Exp(-(dx*dx + dy*dy) * 1.6)
			img.SetRGBA(x, y, horaMix(base, brillo, 0.85*g))
		}
	}
}

// horaCardPNG dibuja el reloj, la fecha y la zona en una imagen lista para
// enviar como foto con pie de foto.
func horaCardPNG(v horaView) ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, horaCardW*horaCardSS, horaCardH*horaCardSS))
	cv := &horaCanvas{img: img, ss: horaCardSS}
	horaCardBackground(img)

	cian := horaColor(0x7f, 0xe9, 0xff, 1)
	rosa := horaColor(0xff, 0x9e, 0xcb, 1)
	tinta := horaColor(0xea, 0xfc, 0xff, 1)

	// Burbujas suaves, como las de la plantilla HTML.
	cv.fillCircle(140, 620, 130, horaColor(0x7f, 0xe9, 0xff, 0.05))
	cv.fillCircle(1090, 190, 90, horaColor(0xff, 0x9e, 0xcb, 0.05))
	cv.fillCircle(1010, 660, 60, horaColor(0x7f, 0xe9, 0xff, 0.04))

	// Panel con borde cian.
	cv.fillRound(60, 50, 1140, 710, 46, horaColor(0x7f, 0xe9, 0xff, 0.22))
	cv.fillRound(62, 52, 1138, 708, 44, horaColor(0x06, 0x18, 0x23, 0.93))

	fTitulo, err := horaFace(19*cv.ss, true)
	if err != nil {
		return nil, err
	}
	cv.text("GURA · RELOJ EN VIVO", 600, 128, 4, 1, fTitulo, horaColor(0xea, 0xfc, 0xff, 0.6))
	fTitulo.Close()

	// Anillo de segundos.
	quieto := horaColor(0x7f, 0xe9, 0xff, 0.14)
	cv.ring(600, 362, 168, 7, 1, quieto, quieto)
	frac := (float64(v.at.Second()) + float64(v.at.Nanosecond())/1e9) / 60
	cv.ring(600, 362, 168, 9, frac, cian, rosa)

	fHora, err := horaFace(72*cv.ss, true)
	if err != nil {
		return nil, err
	}
	m := fHora.Metrics()
	baseHora := 362 + (float64(m.Ascent)-float64(m.Descent))/(128*cv.ss)
	cv.text(v.at.Format("15:04:05"), 600, baseHora, 0, 1, fHora, tinta)
	fHora.Close()

	// Lugar: si el nombre es largo se reduce el tamaño hasta que quepa.
	tam := 30.0
	fLugar, err := horaFace(tam*cv.ss, true)
	if err != nil {
		return nil, err
	}
	for cv.textWidth(v.name, fLugar, 0) > 760 && tam > 18 {
		fLugar.Close()
		tam -= 3
		if fLugar, err = horaFace(tam*cv.ss, true); err != nil {
			return nil, err
		}
	}
	cv.text(v.name, 600, 588, 0, 1, fLugar, tinta)
	fLugar.Close()

	fFecha, err := horaFace(23*cv.ss, false)
	if err != nil {
		return nil, err
	}
	cv.text(horaFechaES(v.at), 600, 630, 0, 1, fFecha, horaColor(0xea, 0xfc, 0xff, 0.78))
	fFecha.Close()

	zona := "UTC" + v.at.Format("-07:00")
	if v.label != "" && v.label != "Local" {
		zona += " · " + v.label
	}
	fZona, err := horaFace(16*cv.ss, false)
	if err != nil {
		return nil, err
	}
	ancho := cv.textWidth(zona, fZona, 0)
	cv.fillRound(600-ancho/2-16, 652, 600+ancho/2+16, 694, 21, horaColor(0x7f, 0xe9, 0xff, 0.10))
	cv.text(zona, 600, 678, 0, 1, fZona, cian)
	fZona.Close()

	card := image.NewRGBA(image.Rect(0, 0, horaCardW, horaCardH))
	draw.CatmullRom.Scale(card, card.Bounds(), img, img.Bounds(), draw.Src, nil)
	var buf bytes.Buffer
	if err := png.Encode(&buf, card); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// cmdHora manda el reloj como imagen con pie de foto. Si dibujar o subir la
// imagen falla, manda el mismo reloj en texto.
func (c *msgCtx) cmdHora() {
	v, ok := c.horaNow()
	if !ok {
		return
	}
	caption := "🕐 *" + v.name + "* · " + v.at.Format("15:04:05") + "\n" + horaFechaES(v.at)
	card, err := horaCardPNG(v)
	if err != nil {
		fmt.Printf("⚠️  hora: %v\n", err)
		c.reply(horaFallback(v))
		return
	}
	if err := c.sendImageData(card, "image/png", caption); err != nil {
		fmt.Printf("⚠️  hora: %v\n", err)
		c.reply(horaFallback(v))
	}
}

// ─────────────────────────── Comandos: device ───────────────────────────

// cmdDevice cuenta de qué dispositivo viene el mensaje (o el citado) con lo
// único que expone WhatsApp: el prefijo del ID, el modo de direccionamiento
// (PN/LID), el tipo de cifrado del chat y los metadatos del mensaje.
func (c *msgCtx) cmdDevice() {
	if c.evt == nil || c.evt.Message == nil {
		c.reply("No tengo el mensaje a mano para analizarlo.")
		return
	}
	info := c.info
	msgID := string(info.ID)
	quoted := false
	ci := quotedContext(c.evt.Message)
	if ci != nil && ci.GetStanzaID() != "" {
		msgID = ci.GetStanzaID()
		quoted = true
	}

	device, prefix := deviceFromMessageID(msgID)

	kind := "Signal 1:1 (sesión cifrada entre tu dispositivo y el suyo)"
	switch {
	case strings.HasSuffix(info.Chat.String(), "@newsletter"):
		kind = "canal: sin cifrado de extremo a extremo"
	case strings.HasSuffix(info.Chat.String(), "@broadcast"):
		kind = "difusión: una copia cifrada 1:1 por destinatario"
	case info.IsGroup:
		kind = "Sender Key del grupo (cifrado de grupo, clave repartida entre miembros)"
	}

	mode := "PN: número de teléfono"
	if info.AddressingMode == types.AddressingModeLID {
		mode = "LID: identidad oculta (cuentas nuevas de WhatsApp)"
	}

	sender := info.Sender.ToNonAD()
	if quoted && ci != nil && ci.GetParticipant() != "" {
		sender = types.NewJID(strings.SplitN(strings.TrimPrefix(ci.GetParticipant(), "@"), "@", 2)[0], types.DefaultUserServer)
	}
	sendName := sender.User
	if info.PushName != "" && !quoted {
		sendName += " (" + info.PushName + ")"
	}

	var sb strings.Builder
	sb.WriteString("📱 *Origen del mensaje*\n\n")
	fmt.Fprintf(&sb, "• De: @%s\n", sendName)
	fmt.Fprintf(&sb, "• Chat: %s (%s)\n", info.Chat.String(), chatKind(info.Chat.String()))
	via := "de este mensaje"
	if quoted {
		via = "del mensaje citado"
	}
	fmt.Fprintf(&sb, "• ID %s: `%s`\n", via, clampText(msgID, 60))
	fmt.Fprintf(&sb, "• Dispositivo probable: *%s*\n", device)
	fmt.Fprintf(&sb, "• Cifrado: %s\n", kind)
	fmt.Fprintf(&sb, "• Dirección: %s\n", mode)
	if prefix != "" {
		fmt.Fprintf(&sb, "• Prefijo del ID: `%s`\n", prefix)
	}
	if info.SenderAlt.User != "" {
		fmt.Fprintf(&sb, "• Identidad alterna: %s\n", info.SenderAlt.String())
	}
	if info.DeviceSentMeta != nil {
		fmt.Fprintf(&sb, "• Enviado desde otro dispositivo tuyo: phash `%s`\n", clampText(info.DeviceSentMeta.Phash, 16))
	}
	fmt.Fprintf(&sb, "• Tipo: %s", info.Type)
	if info.MediaType != "" {
		fmt.Fprintf(&sb, " · media: %s", info.MediaType)
	}
	sb.WriteString("\n")
	fmt.Fprintf(&sb, "• Hora: %s\n", info.Timestamp.Format("2006-01-02 15:04:05"))
	sb.WriteString("\n")
	sb.WriteString("WhatsApp no manda la plataforma en el protocolo. Las pistas que usan los bots son el prefijo del ID (3EB0 = Web/Desktop, BAE5 = móvil, 3A = iPhone) y el modo PN/LID; con mensajes reenviados o antiguos puede fallar.")
	c.reply(sb.String())
}

// quotedContext saca el ContextInfo del mensaje sin importar su tipo.
func quotedContext(m *waE2E.Message) *waE2E.ContextInfo {
	if m == nil {
		return nil
	}
	for _, ci := range []*waE2E.ContextInfo{
		m.GetExtendedTextMessage().GetContextInfo(),
		m.GetImageMessage().GetContextInfo(),
		m.GetVideoMessage().GetContextInfo(),
		m.GetAudioMessage().GetContextInfo(),
		m.GetDocumentMessage().GetContextInfo(),
		m.GetStickerMessage().GetContextInfo(),
		m.GetButtonsResponseMessage().GetContextInfo(),
		m.GetListResponseMessage().GetContextInfo(),
		m.GetInteractiveResponseMessage().GetContextInfo(),
	} {
		if ci != nil {
			return ci
		}
	}
	return nil
}

func chatKind(chat string) string {
	switch {
	case strings.HasSuffix(chat, "@g.us"):
		return "grupo"
	case strings.HasSuffix(chat, "@newsletter"):
		return "canal"
	case strings.HasSuffix(chat, "@broadcast"):
		return "difusión"
	case strings.HasSuffix(chat, "@lid"):
		return "privado (LID)"
	default:
		return "privado"
	}
}

// deviceFromMessageID intenta adivinar la plataforma por el prefijo del ID.
func deviceFromMessageID(id string) (device, prefix string) {
	up := strings.ToUpper(strings.TrimSpace(id))
	switch {
	case strings.HasPrefix(up, "3EB0"):
		return "WhatsApp Web / Desktop o app vinculada (3EB0)", "3EB0"
	case strings.HasPrefix(up, "BAE5"):
		return "WhatsApp en el móvil (BAE5)", "BAE5"
	case strings.HasPrefix(up, "3A"):
		return "iPhone (3A)", "3A"
	case up != "" && up[0] >= '0' && up[0] <= '9':
		return "cliente con ID numérico (Android o puente de Facebook)", "numérico"
	}
	return "sin datos suficientes", ""
}

// ─────────────────────────── Comandos: utilidades ───────────────────────────

func (c *msgCtx) cmdQR() {
	text := strings.TrimSpace(c.args)
	if text == "" {
		c.reply("Uso: " + c.app.findCommand("qr").usage)
		return
	}
	if len(text) > 1000 {
		text = text[:1000]
	}
	png, err := qrcode.Encode(text, qrcode.Medium, 512)
	if err != nil {
		c.reply("❌ No pude generar el QR: " + err.Error())
		return
	}
	if err := c.sendImagePNG(png, "🔳 Código QR"); err != nil {
		c.reply("❌ No pude enviar el QR: " + err.Error())
	}
}

type geoResult struct {
	Results []struct {
		Name      string  `json:"name"`
		Country   string  `json:"country"`
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
	} `json:"results"`
}

type weatherResult struct {
	Current struct {
		Temperature float64 `json:"temperature_2m"`
		Feels       float64 `json:"apparent_temperature"`
		Humidity    int     `json:"relative_humidity_2m"`
		Code        int     `json:"weather_code"`
		Wind        float64 `json:"wind_speed_10m"`
	} `json:"current"`
	Daily struct {
		Max  []float64 `json:"temperature_2m_max"`
		Min  []float64 `json:"temperature_2m_min"`
		Rain []int     `json:"precipitation_probability_max"`
	} `json:"daily"`
}

func (c *msgCtx) cmdClima() {
	ciudad := strings.TrimSpace(c.args)
	if ciudad == "" {
		c.reply("Uso: " + c.app.findCommand("clima").usage)
		return
	}

	var geo geoResult
	u := "https://geocoding-api.open-meteo.com/v1/search?count=1&language=es&format=json&name=" + url.QueryEscape(ciudad)
	if err := httpGetJSON(u, &geo); err != nil {
		c.reply("❌ No pude buscar esa ciudad: " + err.Error())
		return
	}
	if len(geo.Results) == 0 {
		c.reply("🔍 No encontré la ciudad *" + ciudad + "*.")
		return
	}
	g := geo.Results[0]

	var w weatherResult
	u = fmt.Sprintf("https://api.open-meteo.com/v1/forecast?latitude=%.4f&longitude=%.4f&current=temperature_2m,apparent_temperature,relative_humidity_2m,weather_code,wind_speed_10m&daily=temperature_2m_max,temperature_2m_min,precipitation_probability_max&timezone=auto&forecast_days=1",
		g.Latitude, g.Longitude)
	if err := httpGetJSON(u, &w); err != nil {
		c.reply("❌ No pude obtener el clima: " + err.Error())
		return
	}

	max, min, rain := 0.0, 0.0, 0
	if len(w.Daily.Max) > 0 {
		max = w.Daily.Max[0]
	}
	if len(w.Daily.Min) > 0 {
		min = w.Daily.Min[0]
	}
	if len(w.Daily.Rain) > 0 {
		rain = w.Daily.Rain[0]
	}

	c.reply(fmt.Sprintf(
		"🌤️ *Clima en %s, %s*\n\n• Estado: %s\n• Temperatura: *%.1f °C* (sensación %.1f °C)\n• Máx/Mín: %.1f / %.1f °C\n• Humedad: %d%%\n• Viento: %.1f km/h\n• Prob. de lluvia: %d%%",
		g.Name, g.Country, weatherName(w.Current.Code), w.Current.Temperature, w.Current.Feels,
		max, min, w.Current.Humidity, w.Current.Wind, rain,
	))
}

func (c *msgCtx) cmdEncuesta() {
	parts := strings.Split(c.args, "|")
	if len(parts) < 3 {
		c.reply("Uso: " + c.app.findCommand("encuesta").usage + "\nEjemplo: .encuesta ¿Pizza o sushi? | Pizza | Sushi")
		return
	}
	pregunta := strings.TrimSpace(parts[0])
	var opciones []string
	for _, p := range parts[1:] {
		if o := strings.TrimSpace(p); o != "" {
			opciones = append(opciones, o)
		}
	}
	if pregunta == "" || len(opciones) < 2 {
		c.reply("La encuesta necesita una pregunta y al menos 2 opciones separadas por *|*.")
		return
	}
	if len(opciones) > 12 {
		opciones = opciones[:12]
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := c.client.SendMessage(ctx, c.chat, c.client.BuildPollCreation(pregunta, opciones, 1)); err != nil {
		c.reply("❌ No pude crear la encuesta: " + err.Error())
	}
}

func (c *msgCtx) cmdAcortar() {
	raw := strings.TrimSpace(c.args)
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		c.reply("Uso: " + c.app.findCommand("acortar").usage)
		return
	}

	var out string
	u := "https://is.gd/create.php?format=simple&url=" + url.QueryEscape(raw)
	if err := httpGetText(u, &out); err != nil {
		c.reply("❌ No pude acortar el enlace: " + err.Error())
		return
	}
	out = strings.TrimSpace(out)
	if !strings.HasPrefix(out, "http") {
		c.reply("❌ El servicio respondió: " + out)
		return
	}
	c.reply("🔗 " + out)
}

// ─────────────────────────── Comandos: IA ───────────────────────────

func aiModelAllowed() bool {
	if len(aiModels) == 0 {
		return true
	}
	for _, m := range aiModels {
		if m == aiModel {
			return true
		}
	}
	return false
}

type aiMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type aiRequest struct {
	Model       string      `json:"model"`
	Messages    []aiMessage `json:"messages"`
	MaxTokens   int         `json:"max_tokens"`
	Temperature float64     `json:"temperature"`
}

type aiResponse struct {
	Choices []struct {
		Message aiMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *msgCtx) cmdAI() {
	pregunta := strings.TrimSpace(c.args)
	if pregunta == "" {
		c.reply("Uso: " + c.app.findCommand("ai").usage)
		return
	}
	if aiKey == "" {
		// Sin clave propia se usa DeepSeek de YOSOYYO (gratis), igual que el
		// bot de Python.
		c.cmdDeepSeek()
		return
	}
	if !aiModelAllowed() {
		c.reply("⚠️ El modelo configurado no está permitido. Revisa `AI_MODEL` y `AI_MODELS`.")
		return
	}

	used := c.app.aiTake(c.userKey)

	presence(c.client, c.chat, types.ChatPresenceComposing)

	body, _ := json.Marshal(aiRequest{
		Model: aiModel,
		Messages: []aiMessage{
			{Role: "system", Content: "Eres un asistente útil dentro de un chat de WhatsApp. Responde en el idioma del usuario, de forma breve y clara, sin markdown ni tablas (máximo 700 caracteres)."},
			{Role: "user", Content: pregunta},
		},
		MaxTokens:   600,
		Temperature: 0.7,
	})

	req, err := http.NewRequest(http.MethodPost, aiBase+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		c.reply("❌ No pude preparar la petición: " + err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+aiKey)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req = req.WithContext(ctx)

	presence(c.client, c.chat, types.ChatPresencePaused)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.reply("❌ No pude conectar con la IA: " + err.Error())
		return
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var out aiResponse
	if err := json.Unmarshal(data, &out); err != nil {
		c.reply("❌ Respuesta inesperada de la IA (HTTP " + strconv.Itoa(resp.StatusCode) + ").")
		return
	}
	if resp.StatusCode != http.StatusOK || len(out.Choices) == 0 {
		msg := "error desconocido"
		if out.Error != nil {
			msg = out.Error.Message
		}
		c.reply(fmt.Sprintf("❌ La IA respondió %d: %s", resp.StatusCode, clampText(msg, 300)))
		return
	}

	answer := strings.TrimSpace(out.Choices[0].Message.Content)
	if answer == "" {
		c.reply("🤖 La IA no devolvió texto.")
		return
	}
	c.reply(fmt.Sprintf("%s\n\n_🤖 %s · %d usos hoy_", answer, aiModel, used))
}

// ─────────────────── APIs gratuitas (portadas de Bot.python) ───────────────────
//
// Estos métodos vienen del bot de Telegram de Andresv27728/Bot.python. Todas
// las claves que usan son públicas y gratuitas, así que funcionan en un hosting
// donde no se puede instalar nada.

const (
	yosoKey       = "yosoyyo_free"
	yosoMaxUpload = 45 << 20
	tubeAPIKey    = "66d0abdc85f3b52ac9df11d95ebce90a"
	tubeAPIWorker = "https://royal-forest-deb8.holy-breeze-fec5.workers.dev/"
)

var (
	yosoBases = []string{
		"https://api-yosoyyo-api-ofc.onrender.com",
		"https://yosoyyo-api-2.onrender.com",
	}
	apiHTTP = &http.Client{Timeout: 60 * time.Second}
)

func buildURL(base string, q map[string]string) string {
	if len(q) == 0 {
		return base
	}
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	vals := u.Query()
	for k, v := range q {
		vals.Set(k, v)
	}
	u.RawQuery = vals.Encode()
	return u.String()
}

func firstText(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// jtext devuelve cualquier valor JSON como texto.
func jtext(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case float64:
		if t == math.Trunc(t) && math.Abs(t) < 1e15 {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

func jm(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func ja(v any) []any {
	if l, ok := v.([]any); ok {
		return l
	}
	return nil
}

func numf(m map[string]any, key string) float64 {
	f, _ := m[key].(float64)
	return f
}

func strList(v any) []string {
	var out []string
	for _, item := range ja(v) {
		if s := jtext(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// doRequest hace una petición HTTP y devuelve estado, cuerpo y tipo de contenido.
func doRequest(method, u string, headers map[string]string, body []byte, timeout time.Duration) (int, []byte, string, error) {
	req, err := http.NewRequest(method, u, bytes.NewReader(body))
	if err != nil {
		return 0, nil, "", err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept-Language", "es,en;q=0.8")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := apiHTTP
	if timeout > 0 {
		client = &http.Client{Timeout: timeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	return resp.StatusCode, data, resp.Header.Get("Content-Type"), err
}

// fetchJSONAny trae un JSON arbitrario (mapas y listas sin tipar).
func fetchJSONAny(u string, headers map[string]string) (any, error) {
	h := map[string]string{"Accept": "application/json"}
	for k, v := range headers {
		h[k] = v
	}
	status, body, _, err := doRequest(http.MethodGet, u, h, nil, 45*time.Second)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", status)
	}
	var out any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, errors.New("el servicio devolvió algo que no es JSON")
	}
	return out, nil
}

func getMap(u string) (map[string]any, error) {
	v, err := fetchJSONAny(u, nil)
	if err != nil {
		return nil, err
	}
	return jm(v), nil
}

// ── YOSOYYO API ──

func yosoCall(path string, q map[string]string, method, accept string, payload any, timeout time.Duration) ([]byte, string, error) {
	params := map[string]string{"apiKey": yosoKey}
	for k, v := range q {
		params[k] = v
	}
	headers := map[string]string{"Accept": accept}
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
		headers["Content-Type"] = "application/json"
	}
	var problems []string
	detail := ""
	for _, base := range yosoBases {
		status, data, ctype, err := doRequest(method, buildURL(base+path, params), headers, body, timeout)
		if err != nil {
			problems = append(problems, base+": "+err.Error())
			continue
		}
		if status == http.StatusOK && len(data) > 0 {
			return data, ctype, nil
		}
		var parsed map[string]any
		if json.Unmarshal(data, &parsed) == nil {
			if msg := firstText(jtext(parsed["message"]), jtext(parsed["error"])); msg != "" {
				detail = msg
			}
		}
		problems = append(problems, fmt.Sprintf("%s: HTTP %d", base, status))
	}
	if detail != "" {
		return nil, "", errors.New(detail)
	}
	if len(problems) == 0 {
		return nil, "", errors.New("la API de YOSOYYO no respondió")
	}
	return nil, "", errors.New("la API de YOSOYYO no respondió bien (" + problems[len(problems)-1] + ")")
}

func yosoJSON(path string, q map[string]string, timeout time.Duration) (any, error) {
	body, _, err := yosoCall(path, q, http.MethodGet, "application/json", nil, timeout)
	if err != nil {
		return nil, err
	}
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, errors.New("la API devolvió una respuesta que no entiendo")
	}
	if m, ok := data.(map[string]any); ok {
		if okStatus, isBool := m["status"].(bool); isBool && !okStatus {
			return nil, errors.New(firstText(jtext(m["message"]), "la API rechazó la petición"))
		}
		if result, exists := m["result"]; exists && result != nil {
			return result, nil
		}
	}
	return data, nil
}

func yosoPost(path string, payload any, timeout time.Duration) (any, error) {
	body, _, err := yosoCall(path, nil, http.MethodPost, "application/json", payload, timeout)
	if err != nil {
		return nil, err
	}
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, errors.New("la API devolvió una respuesta que no entiendo")
	}
	return data, nil
}

func yosoBytes(path string, q map[string]string, timeout time.Duration) ([]byte, error) {
	body, ctype, err := yosoCall(path, q, http.MethodGet, "image/*,audio/*,video/*,*/*;q=0.5", nil, timeout)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(ctype, "image/") || strings.HasPrefix(ctype, "audio/") || strings.HasPrefix(ctype, "video/") {
		return body, nil
	}
	var data map[string]any
	if json.Unmarshal(body, &data) == nil {
		if active, _ := data["status"].(bool); active {
			return nil, errors.New("la API devolvió datos en vez del archivo; prueba otra vez")
		}
		if msg := jtext(data["message"]); msg != "" {
			return nil, errors.New(msg)
		}
	}
	return nil, errors.New("la API no devolvió ningún archivo")
}

func (c *msgCtx) needArg(name string) (string, bool) {
	arg := strings.TrimSpace(c.args)
	if arg == "" {
		if cmd := c.app.findCommand(name); cmd != nil {
			c.reply("Uso: " + cmd.usage)
		} else {
			c.reply("Faltan argumentos para ." + name)
		}
		return "", false
	}
	return arg, true
}

func (c *msgCtx) fail(err error) {
	reportError("comando "+c.cmd, err)
	c.reply("❌ " + clampText(err.Error(), 800))
}

func (c *msgCtx) sendImageURL(u, caption string) error {
	data, err := fetchBytes(u, 12<<20)
	if err != nil {
		return err
	}
	return c.sendMediaItem(mediaItem{data: data, mime: http.DetectContentType(data), caption: caption})
}

func (c *msgCtx) sendVideoURL(u, caption string) error {
	data, err := downloadWithProgress("el video de Facebook", u, 50<<20)
	if err != nil {
		return err
	}
	return c.sendMediaItem(mediaItem{data: data, video: true, mime: "video/mp4", caption: caption})
}

func (c *msgCtx) sendDocumentFile(data []byte, name, caption, mimeType string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	resp, err := c.client.Upload(ctx, data, whatsmeow.MediaDocument)
	if err != nil {
		return err
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	msg := &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
		URL:           proto.String(resp.URL),
		DirectPath:    proto.String(resp.DirectPath),
		MediaKey:      resp.MediaKey,
		FileEncSHA256: resp.FileEncSHA256,
		FileSHA256:    resp.FileSHA256,
		FileLength:    proto.Uint64(resp.FileLength),
		Mimetype:      proto.String(mimeType),
		FileName:      proto.String(clampText(name, 120)),
		Caption:       proto.String(clampText(caption, 200)),
	}}
	_, err = c.client.SendMessage(ctx, c.chat, msg)
	return err
}

// ── TikTok (tikwm.com): video sin marca de agua y búsqueda ──

func tikwmURL(u string) string {
	u = strings.TrimSpace(u)
	if strings.HasPrefix(u, "//") {
		return "https:" + u
	}
	if strings.HasPrefix(u, "/") {
		return "https://www.tikwm.com" + u
	}
	return u
}

func tikwmGet(u string, xhr bool) (map[string]any, error) {
	headers := map[string]string{
		"Accept":  "application/json, text/plain, */*",
		"Referer": "https://www.tikwm.com/",
	}
	if xhr {
		headers["X-Requested-With"] = "XMLHttpRequest"
	}
	status, body, _, err := doRequest(http.MethodGet, u, headers, nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("TikTok respondió HTTP %d", status)
	}
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, errors.New("TikTok devolvió una respuesta que no entiendo")
	}
	if code, _ := data["code"].(float64); code != 0 {
		return nil, errors.New(firstText(jtext(data["msg"]), "TikTok no aceptó esa petición"))
	}
	return data, nil
}

func tikwmMedia(item map[string]any) ([]mediaItem, string, error) {
	author := jm(item["author"])
	unique := jtext(author["unique_id"])
	nick := jtext(author["nickname"])
	title := strings.Join(strings.Fields(jtext(item["title"])), " ")
	caption := "🎬 " + firstText(title, "Video de TikTok")
	if unique != "" || nick != "" {
		who := nick
		if unique != "" {
			if who != "" && who != unique {
				who += " (@" + unique + ")"
			} else {
				who = "@" + unique
			}
		}
		caption += "\n👤 " + who
	}

	var items []mediaItem
	if images := strList(item["images"]); len(images) > 0 {
		max := len(images)
		if max > 10 {
			max = 10
		}
		for _, img := range images[:max] {
			data, err := fetchBytes(tikwmURL(img), 12<<20)
			if err != nil {
				continue
			}
			items = append(items, mediaItem{data: data, mime: http.DetectContentType(data)})
		}
	} else {
		play := tikwmURL(jtext(item["play"]))
		if play == "" {
			return nil, "", errors.New("no encontré el video en ese enlace de TikTok")
		}
		data, err := downloadWithProgress("el video de TikTok", play, 50<<20)
		if err != nil {
			return nil, "", err
		}
		items = append(items, mediaItem{data: data, video: true, mime: "video/mp4"})
	}
	if len(items) == 0 {
		return nil, "", errors.New("no pude descargar el video de TikTok")
	}
	return items, caption, nil
}

func tikwmVideo(link string) ([]mediaItem, string, error) {
	link = strings.TrimSpace(link)
	if !strings.HasPrefix(strings.ToLower(link), "http") {
		link = "https://" + strings.TrimLeft(link, "/")
	}
	data, err := tikwmGet(buildURL("https://www.tikwm.com/api/", map[string]string{"url": link, "hd": "1"}), false)
	if err != nil {
		return nil, "", err
	}
	item := jm(data["data"])
	if len(item) == 0 {
		return nil, "", errors.New("ese video no existe, es privado o lo borraron")
	}
	if jtext(item["status"]) == "pending" || jtext(item["video_id"]) == "0" {
		return nil, "", errors.New("el video aún se está procesando; inténtalo otra vez")
	}
	return tikwmMedia(item)
}

func tikwmSearch(q string) ([]map[string]any, error) {
	data, err := tikwmGet(buildURL("https://www.tikwm.com/api/feed/search/", map[string]string{
		"keywords": q, "count": "20", "cursor": "0", "web": "1", "hd": "1",
	}), true)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, v := range ja(jm(data["data"])["videos"]) {
		out = append(out, jm(v))
	}
	return out, nil
}

func (c *msgCtx) tiktokSearchAlbum(q string) {
	c.reply("🔎 Buscando en TikTok: *" + clampText(q, 80) + "*")
	videos, err := tikwmSearch(q)
	if err != nil {
		c.fail(err)
		return
	}
	if len(videos) == 0 {
		c.reply("🔍 No encontré videos de «" + clampText(q, 80) + "» en TikTok.")
		return
	}
	var items []mediaItem
	caption := "🎬 TikTok · " + clampText(q, 80)
	for _, v := range videos {
		if len(items) >= 10 || len(items) >= 3 && items[0].video {
			break
		}
		media, cap, err := tikwmMedia(v)
		if err != nil {
			continue
		}
		items = append(items, media...)
		if len(caption) < 40 {
			caption = cap
		}
	}
	if len(items) == 0 {
		c.reply("❌ Encontré videos, pero no pude bajar ninguno.")
		return
	}
	if len(items) > 10 {
		items = items[:10]
	}
	if err := c.sendMediaItems(items, caption); err != nil {
		c.fail(err)
	}
}

// ── Instagram, Facebook y Spotify (API de YOSOYYO) ──

func (c *msgCtx) cmdInstagram() {
	link, ok := c.needArg("instagram")
	if !ok {
		return
	}
	if !strings.HasPrefix(strings.ToLower(link), "http") {
		link = "https://" + strings.TrimLeft(link, "/")
	}
	c.reply("⬇️ Descargando de *Instagram*...")
	res, err := yosoJSON("/api/instagram", map[string]string{"url": link}, 120*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	result := jm(res)
	media := ja(result["media"])
	if len(media) == 0 {
		c.reply("❌ No encontré foto ni video en ese enlace de Instagram.")
		return
	}
	caption := "📸 " + firstText(jtext(result["title"]), "Instagram")
	if user := jtext(result["username"]); user != "" {
		caption += "\n👤 @" + user
	}
	var items []mediaItem
	for _, entry := range media {
		if len(items) >= 4 {
			break
		}
		m := jm(entry)
		u := jtext(m["url"])
		if u == "" {
			continue
		}
		data, err := downloadWithProgress("el video de Instagram", u, 50<<20)
		if err != nil {
			continue
		}
		items = append(items, mediaItem{
			data:  data,
			video: strings.EqualFold(jtext(m["type"]), "video"),
			mime:  http.DetectContentType(data),
		})
	}
	if len(items) == 0 {
		c.reply("❌ Instagram devolvió contenido, pero no pude descargarlo.")
		return
	}
	if err := c.sendMediaItems(items, caption); err != nil {
		c.fail(err)
	}
}

func (c *msgCtx) cmdFacebook() {
	link, ok := c.needArg("facebook")
	if !ok {
		return
	}
	if !looksLikeLink(link) {
		c.reply("🔗 Facebook no tiene búsqueda por texto: mándame el enlace del video o reel.")
		return
	}
	if i := strings.IndexAny(link, " \t"); i > 0 {
		link = link[:i]
	}
	if !strings.HasPrefix(strings.ToLower(link), "http") {
		link = "https://" + strings.TrimLeft(link, "/")
	}
	c.reply("⬇️ Descargando de *Facebook*...")

	// 1) Se lee la página pública y se sacan los enlaces HD/SD incrustados
	// (misma idea que el scraper fbdl.js de Kersio): sin API y sin cookies.
	media, title, err := facebookDirect(link)
	var fallos []string
	for _, m := range media {
		cap := "🎬 " + firstText(title, "Facebook")
		if m.quality != "" {
			cap += " (" + m.quality + ")"
		}
		if err := c.sendVideoURL(m.url, cap); err != nil {
			fallos = append(fallos, m.quality+": "+err.Error())
			continue
		}
		return
	}

	// 2) Si el scraping no dio nada, se intenta la API de YOSOYYO.
	res, apiErr := yosoJSON("/api/facebook", map[string]string{"url": link}, 120*time.Second)
	if apiErr == nil {
		result := jm(res)
		links := jm(result["links"])
		if video := firstText(jtext(links["HD"]), jtext(links["SD"])); video != "" {
			if err := c.sendVideoURL(video, "🎬 "+firstText(jtext(result["title"]), "Facebook")); err == nil {
				return
			} else {
				fallos = append(fallos, "API: "+err.Error())
			}
		}
	}

	if len(fallos) > 0 {
		c.reply("❌ No pude bajar el video: " + clampText(strings.Join(fallos, " | "), 600))
		return
	}
	msg := "❌ No encontré el video en ese enlace de Facebook. Revisa que sea público."
	if err != nil {
		msg += "\nℹ️ " + clampText(err.Error(), 300)
	}
	c.reply(msg)
}

// ── Facebook directo (scraper de la página pública, sin API) ──

var (
	fbHDKeys = []string{"browser_native_hd_url", "playable_url_quality_hd", "hd_src_no_ratelimit", "hd_src"}
	fbSDKeys = []string{"browser_native_sd_url", "playable_url", "sd_src_no_ratelimit", "sd_src"}

	fbIDRes = []*regexp.Regexp{
		regexp.MustCompile(`[?&]v=(\d{8,})`),
		regexp.MustCompile(`/(?:reel|videos?)/(\d{8,})`),
		regexp.MustCompile(`media_id=(\d{8,})`),
		regexp.MustCompile(`"video_id"\s*:\s*"(\d{8,})"`),
		regexp.MustCompile(`"videoId"\s*:\s*"(\d{8,})"`),
	}

	fbViewsRe     = regexp.MustCompile(`(?i)^[\d.,]+\s*[KMB]?\s*(?:de\s+)?(?:views?|visualizaciones|reproducciones)\s*[·|]\s*`)
	fbReactionsRe = regexp.MustCompile(`(?i)^[\d.,]+\s*[KMB]?\s*(?:de\s+)?(?:reactions?|reacciones)\s*[·|]\s*`)

	// fbUnesc deshace los escapes con los que Facebook mete las URLs en el JSON
	// incrustado (\/ , \u0025 , \u0026 ...).
	fbUnesc = strings.NewReplacer(
		`\/`, "/",
		`\u0025`, "%", `\u0026`, "&", `\u003D`, "=", `\u003F`, "?", `\u003A`, ":",
		`\u002F`, "/", `\u002f`, "/", `\u0023`, "#", `\u0024`, "$",
	)
)

// fbMediaLink es un candidato de descarga: calidad (HD/SD) y URL directa.
type fbMediaLink struct {
	quality string
	url     string
}

const (
	// fbPageTimeout es el tope de una sola página: si Facebook no contesta,
	// se pasa al siguiente User-Agent en vez de esperar los 90 s de mediaHTTP.
	fbPageTimeout = 10 * time.Second
	// fbTotalTimeout limita el scraping entero (página original + /watch +
	// /embed con varios User-Agent) para que el comando siempre responda.
	fbTotalTimeout = 30 * time.Second
)

// fbHTTP es el cliente del scraping de Facebook: timeout corto por petición.
var fbHTTP = &http.Client{Timeout: fbPageTimeout}

// fbAgents son los User-Agent con los que se prueba la página; Facebook sirve
// HTML distinto a cada uno y a veces solo uno trae los enlaces del video.
var fbAgents = []string{
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36",
	browserUA,
	"facebookexternalhit/1.1 (+http://www.facebook.com/externalhit_uatext.php)",
}

// fbErrTimeout cambia los errores de tiempo por un mensaje entendible.
func fbErrTimeout(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return fmt.Errorf("Facebook no respondió en %s", fbPageTimeout)
	}
	return err
}

// fbGetPage descarga una página con el User-Agent indicado y devuelve el
// estado, la URL final (tras redirecciones) y el HTML. Respeta el tope propio
// y el plazo total que traiga ctx.
func fbGetPage(ctx context.Context, u, ua string) (int, string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, fbPageTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, "", "", err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	resp, err := fbHTTP.Do(req)
	if err != nil {
		return 0, "", "", fbErrTimeout(err)
	}
	defer resp.Body.Close()
	page, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, "", "", fbErrTimeout(err)
	}
	return resp.StatusCode, resp.Request.URL.String(), string(page), nil
}

// fbMeta lee el content de un <meta property|name="prop">, en cualquier orden.
func fbMeta(page, prop string) string {
	p := regexp.QuoteMeta(prop)
	for _, re := range []*regexp.Regexp{
		regexp.MustCompile(`(?i)<meta[^>]+(?:property|name)=["']` + p + `["'][^>]+content=["']([^"']*)["']`),
		regexp.MustCompile(`(?i)<meta[^>]+content=["']([^"']*)["'][^>]+(?:property|name)=["']` + p + `["']`),
	} {
		if m := re.FindStringSubmatch(page); len(m) == 2 {
			return htmlReplacer.Replace(m[1])
		}
	}
	return ""
}

// fbPickJSON busca la primera clave del JSON incrustado que tenga valor texto.
func fbPickJSON(page string, keys []string) string {
	for _, k := range keys {
		re := regexp.MustCompile(`"` + regexp.QuoteMeta(k) + `"\s*:\s*"([^"]+)"`)
		if m := re.FindStringSubmatch(page); len(m) == 2 {
			return fbUnesc.Replace(m[1])
		}
	}
	return ""
}

// fbExtractID saca el id numérico del video para reintentar en /watch y /embed.
func fbExtractID(s string) string {
	for _, re := range fbIDRes {
		if m := re.FindStringSubmatch(s); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

// fbCleanTitle quita el "1,2 M de visualizaciones ·" que Facebook antepone.
func fbCleanTitle(t string) string {
	t = fbViewsRe.ReplaceAllString(t, "")
	t = fbReactionsRe.ReplaceAllString(t, "")
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(t), "|"))
}

// facebookDirect recorre la página original y, si hace falta, /watch y /embed
// con varios User-Agent hasta encontrar los enlaces HD/SD del video.
func facebookDirect(link string) ([]fbMediaLink, string, error) {
	type target struct {
		u      string
		agents []string
	}
	queue := []target{{u: link, agents: fbAgents}}
	vistos := map[string]bool{link: true}
	var title, primerError string

	ctx, cancel := context.WithTimeout(context.Background(), fbTotalTimeout)
	defer cancel()

	for i := 0; i < len(queue) && i < 12; i++ {
		if ctx.Err() != nil {
			if primerError == "" {
				primerError = fmt.Sprintf("Facebook no respondió en %s", fbTotalTimeout)
			}
			break
		}
		t := queue[i]
		for _, ua := range t.agents {
			status, finalURL, page, err := fbGetPage(ctx, t.u, ua)
			if err != nil {
				if primerError == "" {
					primerError = err.Error()
				}
				continue
			}
			if title == "" {
				title = fbCleanTitle(firstText(fbMeta(page, "og:title"), fbMeta(page, "og:description")))
			}

			var media []fbMediaLink
			vistas := map[string]bool{}
			add := func(quality, u string) {
				if u == "" || vistas[u] || !strings.HasPrefix(u, "http") || strings.Contains(u, "lookaside.fbsbx.com") {
					return
				}
				vistas[u] = true
				media = append(media, fbMediaLink{quality: quality, url: u})
			}
			add("HD", fbPickJSON(page, fbHDKeys))
			add("SD", fbPickJSON(page, fbSDKeys))
			add("SD", firstText(fbMeta(page, "og:video:secure_url"), fbMeta(page, "og:video:url"), fbMeta(page, "og:video")))
			if len(media) > 0 {
				return media, title, nil
			}

			id := firstText(fbExtractID(finalURL), fbExtractID(page))
			if id != "" {
				for _, extra := range []string{
					"https://www.facebook.com/watch/?v=" + id,
					"https://www.facebook.com/video/embed?video_id=" + id,
					"https://m.facebook.com/watch/?v=" + id,
				} {
					if !vistos[extra] {
						vistos[extra] = true
						queue = append(queue, target{u: extra, agents: fbAgents[:2]})
					}
				}
			}
			if primerError == "" && status != http.StatusOK {
				primerError = fmt.Sprintf("la página respondió HTTP %d", status)
			}
		}
	}

	if primerError != "" {
		return nil, title, errors.New(primerError)
	}
	return nil, title, nil
}

func (c *msgCtx) cmdFbstalk() {
	link, ok := c.needArg("fbstalk")
	if !ok {
		return
	}
	res, err := yosoJSON("/api/fbstalk", map[string]string{"url": link}, 90*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	r := jm(res)
	lines := []string{"🔎 Facebook (" + firstText(jtext(r["type"]), "contenido") + ")"}
	for _, key := range []string{"title", "name"} {
		if v := jtext(r[key]); v != "" {
			lines = append(lines, "📝 "+v)
		}
	}
	author := jm(r["author"])
	if name := jtext(author["name"]); name != "" {
		lines = append(lines, "👤 "+name)
		if u := jtext(author["url"]); u != "" {
			lines = append(lines, "  🔗 "+u)
		}
	}
	if user := jtext(r["username"]); user != "" {
		lines = append(lines, "👤 @"+user)
	}
	stats := jm(r["stats"])
	if likes := jtext(stats["likes"]); likes != "" {
		lines = append(lines, "👍 "+likes+" me gusta")
	}
	if views := jtext(stats["views"]); views != "" {
		lines = append(lines, "👀 "+views+" vistas")
	}
	if u := jtext(r["url"]); u != "" {
		lines = append(lines, "🔗 "+u)
	}
	if len(lines) == 1 {
		c.reply("❌ No encontré información en ese enlace.")
		return
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3000))
}

func (c *msgCtx) cmdSpotify() {
	q, ok := c.needArg("spotify")
	if !ok {
		return
	}
	res, err := yosoJSON("/api/spotifysearch", map[string]string{"q": q}, 120*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	tracks := ja(jm(res)["tracks"])
	if len(tracks) == 0 {
		c.reply("🔍 No encontré canciones de «" + clampText(q, 80) + "» en Spotify.")
		return
	}
	lines := []string{"🎧 Spotify: " + q, ""}
	for i, t := range tracks {
		if i >= 5 {
			break
		}
		track := jm(t)
		var artists []string
		for _, a := range ja(track["artists"]) {
			if n := jtext(jm(a)["name"]); n != "" {
				artists = append(artists, n)
			}
		}
		ms := int(numf(track, "duration_ms"))
		stamp := "?"
		if ms > 0 {
			stamp = fmt.Sprintf("%d:%02d", ms/60000, ms/1000%60)
		}
		lines = append(lines, fmt.Sprintf("• %s — %s (%s)", jtext(track["name"]), firstText(strings.Join(artists, ", "), "?"), stamp))
		if u := jtext(track["url"]); u != "" {
			lines = append(lines, "  🔗 "+u)
		}
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

func (c *msgCtx) cmdSpotifyDL() {
	link, ok := c.needArg("spotifydl")
	if !ok {
		return
	}
	c.reply("⬇️ Descargando de *Spotify*...")
	res, err := yosoJSON("/api/spotifydl", map[string]string{"url": link}, 240*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	r := jm(res)
	dl := jtext(r["dl"])
	if dl == "" {
		c.reply("❌ No pude descargar esa canción de Spotify.")
		return
	}
	data, err := downloadWithProgress("la canción de Spotify", dl, 60<<20)
	if err != nil {
		c.fail(err)
		return
	}
	title := firstText(jtext(r["title"]), "Spotify")
	if author := jtext(r["author"]); author != "" {
		title = author + " - " + title
	}
	if err := c.sendAudioFile(data, dlInfo{title: title}); err != nil {
		c.fail(err)
	}
}

// ── MediaFire (se lee la página y se baja el enlace directo) ──

var (
	mfFileRe  = regexp.MustCompile(`<div class="filename">([^<]+)</div>`)
	mfSizeRe  = regexp.MustCompile(`Download \(([^)]+)\)`)
	mfHrefRes = []*regexp.Regexp{
		regexp.MustCompile(`aria-label="Download file"[^>]*href="([^"]+)"`),
		regexp.MustCompile(`id="downloadButton"[^>]*href="([^"]+)"`),
		regexp.MustCompile(`href="(https?://download[^"]+)"`),
		regexp.MustCompile(`href="(//download[^"]+)"`),
	}
)

func (c *msgCtx) cmdMediafire() {
	raw := strings.TrimSpace(c.args)
	if raw == "" {
		c.reply("Uso: " + c.app.findCommand("mediafire").usage)
		return
	}
	link := strings.Fields(raw)[0]
	if !strings.HasPrefix(strings.ToLower(link), "http") {
		link = "https://" + strings.TrimLeft(link, "/")
	}
	if !strings.Contains(strings.ToLower(link), "mediafire.com/") {
		c.reply("🔗 Mándame un enlace de MediaFire (mediafire.com/file/…).")
		return
	}
	c.reply("⬇️ Leyendo MediaFire...")
	status, page, _, err := doRequest(http.MethodGet, link, map[string]string{
		"Accept": "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8",
	}, nil, 45*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	if status != http.StatusOK || len(page) == 0 {
		c.reply(fmt.Sprintf("❌ MediaFire respondió HTTP %d.", status))
		return
	}
	html := string(page)
	lower := strings.ToLower(html)
	if strings.Contains(lower, "file has been removed") || strings.Contains(lower, "file is unavailable") ||
		strings.Contains(lower, "file you are trying to download is no longer available") {
		c.reply("❌ Ese archivo ya no está disponible en MediaFire.")
		return
	}
	dl := ""
	for _, re := range mfHrefRes {
		if m := re.FindStringSubmatch(html); m != nil {
			dl = m[1]
			break
		}
	}
	if dl == "" {
		c.reply("❌ No encontré el enlace de descarga en esa página (¿es una carpeta o el archivo está bloqueado?).")
		return
	}
	dl = htmlReplacer.Replace(dl)
	if strings.HasPrefix(dl, "//") {
		dl = "https:" + dl
	}
	name := "mediafire"
	if m := mfFileRe.FindStringSubmatch(html); m != nil {
		if n := strings.TrimSpace(htmlReplacer.Replace(m[1])); n != "" {
			name = n
		}
	}
	caption := "📦 " + name
	if m := mfSizeRe.FindStringSubmatch(html); m != nil {
		caption += "\n📏 " + m[1]
	}

	data, err := downloadWithProgress("el archivo de MediaFire", dl, 50<<20)
	if err != nil {
		c.reply("❌ No pude descargar el archivo (¿pasa de 50 MB?). Enlace directo:\n" + dl)
		return
	}
	ext := strings.ToLower(filepath.Ext(name))
	audio := map[string]bool{".mp3": true, ".m4a": true, ".ogg": true, ".opus": true, ".wav": true, ".flac": true, ".aac": true}[ext]
	video := map[string]bool{".mp4": true, ".mkv": true, ".mov": true, ".webm": true, ".avi": true, ".m4v": true}[ext]
	switch {
	case audio:
		err = c.sendAudioFile(data, dlInfo{title: name})
	case video:
		err = c.sendMediaItem(mediaItem{data: data, video: true, mime: "video/mp4", caption: caption})
	default:
		err = c.sendDocumentFile(data, name, caption, http.DetectContentType(data))
	}
	if err != nil {
		c.fail(err)
	}
}

// ── YouTube: búsqueda, Shorts y vista previa de URLs ──

func (c *msgCtx) cmdYTSearch() {
	q, ok := c.needArg("ytsearch")
	if !ok {
		return
	}
	c.reply("🔎 Buscando en YouTube: *" + clampText(q, 120) + "*")
	res, err := yosoJSON("/api/ytsearch", map[string]string{"q": q}, 90*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	videos := ja(res)
	if len(videos) == 0 {
		if m := jm(res); len(m) > 0 {
			videos = []any{m}
		}
	}

	lines := []string{"🔎 Resultados de YouTube: " + clampText(q, 120)}
	shown := 0
	for _, v := range videos {
		if shown >= 8 {
			break
		}
		item := jm(v)
		link := firstText(jtext(item["videoUrl"]), jtext(item["url"]))
		if link == "" {
			continue
		}
		shown++
		line := fmt.Sprintf("%d. %s", shown, clampText(firstText(jtext(item["title"]), "Sin título"), 70))
		if channel := jtext(item["channelName"]); channel != "" {
			line += "\n   👤 " + clampText(channel, 40)
		}
		var meta []string
		if d := jtext(item["duration"]); d != "" {
			meta = append(meta, "⏱ "+d)
		}
		if views := jtext(item["views"]); views != "" {
			meta = append(meta, "👁 "+views)
		}
		if when := jtext(item["publishedAgo"]); when != "" {
			meta = append(meta, "📅 "+when)
		}
		if len(meta) > 0 {
			line += "\n   " + strings.Join(meta, " · ")
		}
		lines = append(lines, line, "   "+link)
	}
	if shown == 0 {
		c.reply("🔍 No encontré videos para «" + clampText(q, 80) + "».")
		return
	}
	lines = append(lines, "", "Baja uno con .play <enlace> o .video <enlace>")
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

func (c *msgCtx) cmdShorts() {
	raw := strings.TrimSpace(c.args)
	if raw == "" {
		c.reply("Uso: " + c.app.findCommand("shorts").usage)
		return
	}
	if youtubeID(raw) == "" {
		c.reply("📱 Mándame el enlace de un Short, por ejemplo:\n.shorts https://youtube.com/shorts/xxxx")
		return
	}
	// Un Short es un video normal de YouTube: se baja a 720p con la ruta de siempre.
	c.args = raw + " 720"
	c.downloadMedia(true)
}

func (c *msgCtx) cmdCurl() {
	raw, ok := c.needArg("curl")
	if !ok {
		return
	}
	link := raw
	if !strings.HasPrefix(strings.ToLower(link), "http") {
		link = "https://" + link
	}
	c.reply("🌐 Consultando *" + clampText(link, 120) + "*...")
	res, err := yosoJSON("/api/cmd", map[string]string{"url": link}, 120*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	page := jm(res)
	final := firstText(jtext(page["final_url"]), link)
	status := strings.TrimSpace(jtext(page["status_code"]) + " " + jtext(page["status_text"]))
	lines := []string{"🌐 " + final, "📡 " + firstText(status, "?")}
	if ctype := jtext(page["content_type"]); ctype != "" {
		lines = append(lines, "📄 "+ctype)
	}
	if size := jtext(page["bytes"]); size != "" {
		line := "📦 " + size + " bytes"
		if truncated, _ := page["truncated"].(bool); truncated {
			line += " (cuerpo recortado por la API)"
		}
		lines = append(lines, line)
	}
	if body := strings.TrimSpace(jtext(page["body"])); body != "" {
		lines = append(lines, "", codeBlock(clampText(body, 900), 1000))
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

// ── Captura de web y subida a servidores ──

func (c *msgCtx) cmdCaptura() {
	link, ok := c.needArg("captura")
	if !ok {
		return
	}
	if !strings.HasPrefix(strings.ToLower(link), "http") {
		link = "https://" + link
	}
	c.reply("🖥 Tomando la captura...")
	data, err := yosoBytes("/api/ssweb", map[string]string{"url": link}, 150*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	if err := c.sendMediaItem(mediaItem{data: data, mime: http.DetectContentType(data), caption: "🖥 " + link}); err != nil {
		c.fail(err)
	}
}

func (c *msgCtx) cmdToURL() {
	link, ok := c.needArg("tourl")
	if !ok {
		return
	}
	if !strings.HasPrefix(strings.ToLower(link), "http") {
		c.reply("🔗 Mándame una URL completa que empiece por http:// o https://")
		return
	}
	c.reply("☁️ Subiendo el archivo...")
	res, err := yosoPost("/api/tourl", map[string]string{"url": link}, 240*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	results := ja(jm(res)["results"])
	if len(results) == 0 {
		c.reply("❌ Ningún servidor de subida aceptó ese archivo.")
		return
	}
	lines := []string{"☁️ Enlaces del archivo:"}
	for i, r := range results {
		if i >= 5 {
			break
		}
		item := jm(r)
		lines = append(lines, "• "+firstText(jtext(item["host"]), "?")+": "+jtext(item["url"]))
		if exp := jtext(item["expires"]); exp != "" {
			lines = append(lines, "  ⏳ "+exp)
		}
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3000))
}

func (c *msgCtx) cmdYTMusic() {
	q, ok := c.needArg("ytmusic")
	if !ok {
		return
	}
	res, err := fetchJSONAny(buildURL("https://api.omegatech.app/api/download/play", map[string]string{
		"action": "search", "query": q, "format": "mp3",
	}), nil)
	if err != nil {
		c.fail(err)
		return
	}
	root := jm(res)
	if success, isBool := root["success"].(bool); isBool && !success {
		c.reply("❌ YouTube Music: " + firstText(jtext(root["error"]), jtext(root["message"]), "no respondió"))
		return
	}
	data := root
	if inner := jm(root["data"]); len(inner) > 0 {
		data = inner
	}
	lines := []string{"🎧 YouTube Music: " + q}
	seen := map[string]bool{}
	top := jm(data["topResult"])
	if title := jtext(top["title"]); title != "" {
		if id := jtext(top["videoId"]); id != "" {
			seen[id] = true
			lines = append(lines, "\n⭐ Mejor resultado: "+title+"\n   https://www.youtube.com/watch?v="+id)
		}
	}
	shown := 0
	for _, s := range ja(data["songs"]) {
		if shown >= 8 {
			break
		}
		song := jm(s)
		title := jtext(song["title"])
		id := jtext(song["videoId"])
		if title == "" || (id != "" && seen[id]) {
			continue
		}
		if id != "" {
			seen[id] = true
		}
		shown++
		line := fmt.Sprintf("%d. %s", shown, title)
		if artist := jtext(song["artist"]); artist != "" {
			line += " — " + artist
		}
		lines = append(lines, line)
		if id != "" {
			lines = append(lines, "   https://www.youtube.com/watch?v="+id)
		}
	}
	if shown == 0 {
		for i, a := range ja(data["albums"]) {
			if i >= 5 {
				break
			}
			album := jm(a)
			if title := jtext(album["title"]); title != "" {
				lines = append(lines, "💿 "+title+" — "+jtext(album["artist"]))
			}
		}
	}
	lines = append(lines, "", "Descarga una con .play <enlace>")
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

// ── YouTube por API: YOSOYYO /api/youtube/v2 y TubeAPI ──

var (
	ytLinkRe = regexp.MustCompile(`(?i)((?:https?://)?(?:www\.|m\.)?(?:youtube\.com|youtu\.be)/\S+)`)
	ytIDRe   = regexp.MustCompile(`(?:youtu\.be/|youtube\.com/(?:embed/|live/|shorts/|v/)|[?&]v=)([A-Za-z0-9_-]{11})`)
	ytBareID = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
)

func youtubeID(s string) string {
	s = strings.TrimSpace(s)
	if ytBareID.MatchString(s) {
		return s
	}
	if m := ytIDRe.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

func qualityOf(item map[string]any) int {
	m := regexp.MustCompile(`(\d{3,4})p?`).FindStringSubmatch(strings.ToLower(jtext(item["quality"])))
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

const ytCoverUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// La API de Gura es el proveedor primario de .play y .play2: busca en YouTube,
// convierte el audio a MP3 y sirve el video en MP4.
const (
	guraAPIBase   = "https://api-gura-test.onrender.com"
	guraAPISearch = guraAPIBase + "/search/youtube?q="
	guraAPIAudio  = guraAPIBase + "/download/ytmp3?url="
	guraAPIVideo  = guraAPIBase + "/download/ytmp4?url="
)

// ytResult es un resultado de búsqueda de YouTube (del API de Gura o de oEmbed).
type ytResult struct {
	title    string
	channel  string
	duration string // "4:12", tal cual lo da la API
	imageUrl string
	link     string
	id       string
}

// youtubeMeta saca el título y el canal del video con oEmbed, que no necesita
// claves de API.
func youtubeMeta(id string) (string, string) {
	if id == "" {
		return "", ""
	}
	u := "https://www.youtube.com/oembed?format=json&url=" + url.QueryEscape("https://www.youtube.com/watch?v="+id)
	status, body, _, err := doRequest(http.MethodGet, u, map[string]string{
		"User-Agent": ytCoverUA,
		"Accept":     "application/json",
	}, nil, 10*time.Second)
	if err != nil || status != http.StatusOK {
		return "", ""
	}
	var data struct {
		Title      string `json:"title"`
		AuthorName string `json:"author_name"`
	}
	if json.Unmarshal(body, &data) != nil {
		return "", ""
	}
	return strings.TrimSpace(data.Title), strings.TrimSpace(data.AuthorName)
}

// guraYTSearch usa el API rápido de Gura para buscar en YouTube. Devuelve la
// lista de resultados (hasta 20) o error si la API no responde.
func guraYTSearch(q string) ([]ytResult, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, errors.New("búsqueda vacía")
	}
	u := guraAPISearch + url.QueryEscape(q)
	status, body, _, err := doRequest(http.MethodGet, u, map[string]string{
		"User-Agent": ytCoverUA,
		"Accept":     "application/json",
	}, nil, 45*time.Second)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", status)
	}
	var data struct {
		Status bool `json:"status"`
		Result []struct {
			Title    string `json:"title"`
			Channel  string `json:"channel"`
			Duration string `json:"duration"`
			ImageUrl string `json:"imageUrl"`
			Link     string `json:"link"`
		} `json:"result"`
	}
	if json.Unmarshal(body, &data) != nil {
		return nil, errors.New("respuesta no válida")
	}
	if !data.Status {
		return nil, errors.New("la búsqueda falló")
	}
	out := make([]ytResult, 0, len(data.Result))
	for _, it := range data.Result {
		out = append(out, ytResult{
			title:    strings.TrimSpace(it.Title),
			channel:  strings.TrimSpace(it.Channel),
			duration: strings.TrimSpace(it.Duration),
			imageUrl: strings.TrimSpace(it.ImageUrl),
			link:     strings.TrimSpace(it.Link),
			id:       youtubeID(it.Link),
		})
	}
	return out, nil
}

// ytDurationSeconds pasa "4:12" o "1:02:03" a segundos.
func ytDurationSeconds(s string) float64 {
	total := 0.0
	for _, part := range strings.Split(strings.TrimSpace(s), ":") {
		n, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if err != nil {
			return 0
		}
		total = total*60 + n
	}
	return total
}

// guraMedia es lo que devuelve la API de Gura al pedir una descarga: un enlace
// directo (caduca en unos 10 minutos), el título, el canal y la duración.
type guraMedia struct {
	title    string
	channel  string
	url      string
	height   int
	duration float64
}

// guraYTDownload pide a la API de Gura el MP3 (/download/ytmp3) o el MP4
// (/download/ytmp4) de un enlace de YouTube. Para video elige, entre los
// formatos que devuelve la API, el más alto que no pase de `height`; si ninguno
// cabe, el más bajo.
func guraYTDownload(link string, video bool, height int) (guraMedia, error) {
	endpoint := guraAPIAudio
	if video {
		endpoint = guraAPIVideo
	}
	status, body, _, err := doRequest(http.MethodGet, endpoint+url.QueryEscape(link), map[string]string{
		"User-Agent": ytCoverUA,
		"Accept":     "application/json",
	}, nil, 120*time.Second)
	if err != nil {
		return guraMedia{}, err
	}
	if status != http.StatusOK {
		return guraMedia{}, fmt.Errorf("HTTP %d", status)
	}
	var data struct {
		Status bool   `json:"status"`
		Error  string `json:"error"`
		Result struct {
			Title    string `json:"title"`
			Url      string `json:"url"`
			Channel  string `json:"channel"`
			Duration string `json:"duration"`
			Quality  string `json:"quality"`
			Formats  []struct {
				Height int    `json:"height"`
				Url    string `json:"url"`
			} `json:"formats"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return guraMedia{}, errors.New("la API de descarga devolvió una respuesta que no entiendo")
	}
	if !data.Status {
		return guraMedia{}, errors.New(firstText(strings.TrimSpace(data.Error), "la API de descarga rechazó ese video"))
	}
	out := guraMedia{
		title:    strings.TrimSpace(data.Result.Title),
		channel:  strings.TrimSpace(data.Result.Channel),
		url:      strings.TrimSpace(data.Result.Url),
		duration: ytDurationSeconds(data.Result.Duration),
	}
	if video {
		best := -1
		for i, f := range data.Result.Formats {
			if strings.TrimSpace(f.Url) == "" || f.Height <= 0 {
				continue
			}
			if best < 0 {
				best = i
				continue
			}
			bh := data.Result.Formats[best].Height
			fits, bestFits := height <= 0 || f.Height <= height, height <= 0 || bh <= height
			switch {
			case fits && !bestFits, fits && bestFits && f.Height > bh, !fits && !bestFits && f.Height < bh:
				best = i
			}
		}
		if best >= 0 {
			out.url = strings.TrimSpace(data.Result.Formats[best].Url)
			out.height = data.Result.Formats[best].Height
		} else if q, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(data.Result.Quality), "p")); err == nil {
			out.height = q
		}
	}
	if out.url == "" {
		return guraMedia{}, errors.New("la API de descarga no devolvió el archivo")
	}
	return out, nil
}

// ── Tarjeta de descarga: .play y .play2 mandan una tarjeta con la portada y la
// información de la canción antes del archivo.

const (
	playCardW  = 1080
	playCardH  = 620
	playCardSS = 2
)

type playCardInfo struct {
	title    string
	channel  string
	duration string
	video    bool
	height   int
}

// playCover escala y recorta la imagen para llenar w×h, como object-fit: cover.
func playCover(src image.Image, w, h int) *image.RGBA {
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	sb := src.Bounds()
	if sb.Dx() <= 0 || sb.Dy() <= 0 {
		return out
	}
	scale := math.Max(float64(w)/float64(sb.Dx()), float64(h)/float64(sb.Dy()))
	nw, nh := float64(sb.Dx())*scale, float64(sb.Dy())*scale
	x0, y0 := (float64(w)-nw)/2, (float64(h)-nh)/2
	dst := image.Rect(int(math.Floor(x0)), int(math.Floor(y0)), int(math.Ceil(x0+nw)), int(math.Ceil(y0+nh)))
	draw.CatmullRom.Scale(out, dst, src, sb, draw.Over, nil)
	return out
}

// playRoundMask deja esquinas redondeadas en la imagen (con borde suave).
func playRoundMask(img *image.RGBA, radius float64) {
	b := img.Bounds()
	cx, cy := float64(b.Dx())/2, float64(b.Dy())/2
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			qx := math.Abs(float64(x)+0.5-cx) - (cx - radius)
			qy := math.Abs(float64(y)+0.5-cy) - (cy - radius)
			sd := math.Hypot(math.Max(qx, 0), math.Max(qy, 0)) + math.Min(math.Max(qx, qy), 0) - radius
			if sd <= -1 {
				continue
			}
			a := 0.5 - sd
			if a <= 0 {
				img.SetRGBA(x, y, color.RGBA{})
				continue
			}
			if a > 1 {
				a = 1
			}
			c := img.RGBAAt(x, y)
			c.R = uint8(float64(c.R) * a)
			c.G = uint8(float64(c.G) * a)
			c.B = uint8(float64(c.B) * a)
			c.A = uint8(float64(c.A) * a)
			img.SetRGBA(x, y, c)
		}
	}
}

// playWrap parte el texto en líneas que caben en maxW (hasta maxLines).
func playWrap(cv *horaCanvas, s string, face font.Face, maxW float64, maxLines int) []string {
	var out []string
	cur := ""
	for _, w := range strings.Fields(s) {
		try := w
		if cur != "" {
			try = cur + " " + w
		}
		if cv.textWidth(try, face, 0) <= maxW {
			cur = try
			continue
		}
		if cur != "" {
			out = append(out, cur)
		}
		cur = w
	}
	if cur != "" {
		out = append(out, cur)
	}
	if len(out) == 0 {
		return nil
	}
	// Si sobra texto, la última línea termina en puntos suspensivos y se recorta
	// carácter a carácter para que nunca se salga de la tarjeta.
	sobra := len(out) > maxLines
	if sobra {
		out = out[:maxLines]
	}
	last := []rune(out[len(out)-1])
	if sobra || cv.textWidth(string(last), face, 0) > maxW {
		for len(last) > 1 && cv.textWidth(string(last)+"…", face, 0) > maxW {
			last = last[:len(last)-1]
		}
		out[len(out)-1] = strings.TrimSpace(string(last)) + "…"
	}
	return out
}

// playCardPNG dibuja la tarjeta: fondo con la portada, la portada recortada y a
// la derecha el formato, el título, el canal, la duración y el aviso de descarga.
func playCardPNG(info playCardInfo, cover image.Image) ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, playCardW*playCardSS, playCardH*playCardSS))
	cv := &horaCanvas{img: img, ss: playCardSS}

	// Fondo: la portada oscurecida hacia el azul profundo de la tarjeta del reloj.
	fondo := playCover(cover, playCardW*playCardSS, playCardH*playCardSS)
	profundo := color.RGBA{R: 0x02, G: 0x08, B: 0x0d, A: 0xff}
	b := fondo.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			p := fondo.RGBAAt(x, y)
			img.SetRGBA(x, y, horaMix(color.RGBA{R: p.R, G: p.G, B: p.B, A: 0xff}, profundo, 0.76))
		}
	}

	cian := horaColor(0x7f, 0xe9, 0xff, 1)
	rosa := horaColor(0xff, 0x9e, 0xcb, 1)
	tinta := horaColor(0xea, 0xfc, 0xff, 1)
	tenue := horaColor(0xea, 0xfc, 0xff, 0.55)

	cv.fillCircle(150, 560, 150, horaColor(0x7f, 0xe9, 0xff, 0.05))
	cv.fillCircle(980, 120, 90, horaColor(0xff, 0x9e, 0xcb, 0.05))

	// Panel.
	cv.fillRound(40, 40, 1040, 580, 38, horaColor(0x7f, 0xe9, 0xff, 0.20))
	cv.fillRound(42, 42, 1038, 578, 36, horaColor(0x03, 0x0f, 0x17, 0.88))

	// Portada.
	lado := 420
	cv.fillRound(74, 94, float64(74+lado+12), float64(94+lado+12), 34, horaColor(0x7f, 0xe9, 0xff, 0.30))
	thumb := playCover(cover, lado*playCardSS, lado*playCardSS)
	playRoundMask(thumb, 30*playCardSS)
	draw.Draw(img, image.Rect(80*playCardSS, 100*playCardSS, (80+lado)*playCardSS, (100+lado)*playCardSS), thumb, image.Point{}, draw.Over)

	x0, ancho := 550.0, 440.0

	// Etiqueta del formato.
	etiqueta := "AUDIO · MP3"
	if info.video {
		h := info.height
		if h <= 0 {
			h = 480
		}
		etiqueta = fmt.Sprintf("VIDEO · MP4 %dp", h)
	}
	fTag, err := horaFace(15*cv.ss, true)
	if err != nil {
		return nil, err
	}
	fw := cv.textWidth(etiqueta, fTag, 2)
	cv.fillRound(x0, 100, x0+fw+36, 146, 23, horaColor(0x7f, 0xe9, 0xff, 0.14))
	cv.text(etiqueta, x0+18, 130, 2, 0, fTag, cian)
	fTag.Close()

	// Título en hasta tres líneas.
	titulo := firstText(strings.TrimSpace(info.title), "YouTube")
	fTitulo, err := horaFace(38*cv.ss, true)
	if err != nil {
		return nil, err
	}
	lineas := playWrap(cv, titulo, fTitulo, ancho, 3)
	for i, ln := range lineas {
		cv.text(ln, x0, 212+float64(i)*48, 0, 0, fTitulo, tinta)
	}
	fTitulo.Close()

	base := 212 + float64(len(lineas)-1)*48 + 46
	if info.channel != "" {
		fCanal, err := horaFace(23*cv.ss, false)
		if err != nil {
			return nil, err
		}
		if lin := playWrap(cv, info.channel, fCanal, ancho, 1); len(lin) > 0 {
			cv.text(lin[0], x0, base, 0, 0, fCanal, rosa)
		}
		fCanal.Close()
	}

	// Datos: duración y formato.
	stats := func(x float64, label, value string) error {
		fL, err := horaFace(14*cv.ss, true)
		if err != nil {
			return err
		}
		cv.text(label, x, 452, 3, 0, fL, tenue)
		fL.Close()
		fV, err := horaFace(26*cv.ss, true)
		if err != nil {
			return err
		}
		cv.text(value, x, 490, 0, 0, fV, tinta)
		fV.Close()
		return nil
	}
	if err := stats(x0, "DURACION", firstText(strings.TrimSpace(info.duration), "—")); err != nil {
		return nil, err
	}
	formato := "MP3"
	if info.video {
		h := info.height
		if h <= 0 {
			h = 480
		}
		formato = fmt.Sprintf("MP4 %dp", h)
	}
	if err := stats(x0+230, "FORMATO", formato); err != nil {
		return nil, err
	}

	// Pie.
	fPie, err := horaFace(15*cv.ss, true)
	if err != nil {
		return nil, err
	}
	cv.text("DESCARGANDO AHORA...", x0, 546, 3, 0, fPie, cian)
	fPie.Close()

	card := image.NewRGBA(image.Rect(0, 0, playCardW, playCardH))
	draw.CatmullRom.Scale(card, card.Bounds(), img, img.Bounds(), draw.Src, nil)
	var buf bytes.Buffer
	if err := png.Encode(&buf, card); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// youtubeNotice manda la tarjeta con la portada y la información de la canción
// (formato, título, canal y duración) antes del archivo. Si la portada o la
// tarjeta fallan, manda la imagen con el pie de siempre y, si no, el texto.
func (c *msgCtx) youtubeNotice(r ytResult, video bool, height int) {
	// Si la búsqueda no dio título, lo sacamos con oEmbed.
	if r.title == "" && r.id != "" {
		t, a := youtubeMeta(r.id)
		if t != "" {
			r.title = t
		}
		if a != "" && r.channel == "" {
			r.channel = a
		}
	}

	kind := "🎵 *MP3*"
	if video {
		if height <= 0 {
			height = 480
		}
		kind = fmt.Sprintf("🎬 *MP4 %dp*", height)
	}

	var sb strings.Builder
	if r.title != "" {
		fmt.Fprintf(&sb, "🎧 *%s*\n", clampText(r.title, 180))
	} else {
		sb.WriteString("🎧 *YouTube*\n")
	}
	if r.channel != "" {
		fmt.Fprintf(&sb, "👤 %s\n", clampText(r.channel, 90))
	}
	if r.duration != "" {
		fmt.Fprintf(&sb, "⏱️ %s\n", r.duration)
	}
	fmt.Fprintf(&sb, "📥 Descargando %s...", kind)
	caption := sb.String()

	cover := r.imageUrl
	if cover == "" && r.id != "" {
		cover = "https://i.ytimg.com/vi/" + r.id + "/hqdefault.jpg"
	}
	if cover != "" {
		if raw, err := fetchBytes(cover, 12<<20); err == nil {
			if src, _, err := image.Decode(bytes.NewReader(raw)); err == nil {
				info := playCardInfo{title: r.title, channel: r.channel, duration: r.duration, video: video, height: height}
				if card, err := playCardPNG(info, src); err == nil {
					if err := c.sendImagePNG(card, ""); err == nil {
						return
					}
				}
			}
		}
		if err := c.sendImageURL(cover, caption); err == nil {
			return
		}
	}
	c.reply(caption)
}

func (c *msgCtx) youtubeAPI(video bool, height int, arg string) {
	var ytRes *ytResult
	link := ""
	if m := ytLinkRe.FindString(arg); m != "" {
		link = m
		if !strings.HasPrefix(strings.ToLower(link), "http") {
			link = "https://" + link
		}
	} else {
		res, err := guraYTSearch(arg)
		if err != nil || len(res) == 0 {
			c.reply("🔍 No encontré ningún video para «" + clampText(arg, 80) + "».")
			return
		}
		r := res[0]
		link = r.link
		ytRes = &r
	}

	id := youtubeID(link)
	if id == "" {
		c.reply("❌ Ese enlace de YouTube no es válido.")
		return
	}
	format := "mp3"
	if video {
		format = "mp4"
	}
	if height == 0 {
		height = 480
	}
	if ytRes != nil {
		c.youtubeNotice(*ytRes, video, height)
	} else {
		c.youtubeNotice(ytResult{id: id}, video, height)
	}

	// Proveedor primario: la API de Gura. Si falla (video privado, API caída,
	// archivo demasiado grande) se sigue con YOSOYYO y TubeAPI como respaldo.
	if m, err := guraYTDownload(link, video, height); err == nil {
		label := firstText(m.title, "el archivo de YouTube")
		if video {
			label = "🎬 " + label
		} else {
			label = "🎧 " + label
		}
		if data, err := downloadWithProgress(label, m.url, yosoMaxUpload); err == nil {
			title := m.title
			if title == "" && ytRes != nil {
				title = ytRes.title
			}
			if title == "" {
				title, _ = youtubeMeta(id)
			}
			info := dlInfo{title: title, duration: m.duration}
			if video {
				err = c.sendVideoFile(data, info)
			} else {
				err = c.sendAudioFile(data, info)
			}
			if err == nil {
				return
			}
			c.fail(err)
			return
		}
	}

	if res, err := yosoJSON("/api/youtube/v2", map[string]string{"url": link, "format": format}, 180*time.Second); err == nil {
		if c.sendYosoMedia(res, video, height) {
			return
		}
	}

	url, title, duration, err := tubeapiMedia(id, format)
	if err != nil {
		c.fail(err)
		return
	}
	data, err := downloadWithProgress(firstText(title, "el archivo de YouTube"), url, yosoMaxUpload)
	if err != nil {
		c.reply("❌ No pude descargar el archivo: " + err.Error())
		return
	}
	info := dlInfo{title: title, duration: duration}
	if video {
		err = c.sendVideoFile(data, info)
	} else {
		err = c.sendAudioFile(data, info)
	}
	if err != nil {
		c.fail(err)
	}
}

func (c *msgCtx) sendYosoMedia(res any, video bool, height int) bool {
	root := jm(res)
	var picked []map[string]any
	for _, r := range ja(root["results"]) {
		item := jm(r)
		if jtext(item["download"]) == "" {
			continue
		}
		kind := strings.ToLower(jtext(item["type"]))
		if video {
			if kind != "video" {
				continue
			}
		} else {
			if kind != "audio" {
				continue
			}
		}
		picked = append(picked, item)
	}
	sort.SliceStable(picked, func(i, j int) bool { return qualityOf(picked[i]) < qualityOf(picked[j]) })
	title := firstText(jtext(root["title"]), "YouTube")
	duration := numf(root, "duration")
	for i := len(picked) - 1; i >= 0; i-- {
		item := picked[i]
		quality := qualityOf(item)
		if video && height > 0 && quality > height {
			continue
		}
		if size, _ := strconv.ParseFloat(strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, jtext(item["fileSize"])), 64); size > float64(yosoMaxUpload) {
			continue
		}
		data, err := downloadWithProgress(title, jtext(item["download"]), yosoMaxUpload)
		if err != nil {
			continue
		}
		info := dlInfo{title: title, duration: duration}
		if video {
			if err := c.sendVideoFile(data, info); err == nil {
				return true
			}
		} else if err := c.sendAudioFile(data, info); err == nil {
			return true
		}
	}
	return false
}

func tubeapiJSON(params map[string]string) (map[string]any, error) {
	status, body, _, err := doRequest(http.MethodGet, buildURL(tubeAPIWorker, params), map[string]string{
		"Accept":  "application/json",
		"Referer": "https://tubeapi.org/",
		"Origin":  "https://tubeapi.org",
	}, nil, 45*time.Second)
	if err != nil {
		return nil, err
	}
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("TubeAPI respondió HTTP %d y no era JSON", status)
	}
	if status != http.StatusOK || jtext(data["status"]) == "fail" {
		return nil, fmt.Errorf("TubeAPI falló (HTTP %d): %s", status,
			firstText(jtext(data["message"]), jtext(data["error"])))
	}
	return data, nil
}

func tubeapiMedia(id, format string) (string, string, float64, error) {
	init, err := tubeapiJSON(map[string]string{
		"v": id, "f": format, "e": "i", "api_key": tubeAPIKey,
		"_": strconv.FormatInt(time.Now().UnixMilli(), 10),
	})
	if err != nil {
		return "", "", 0, err
	}
	statusURL := jtext(init["statusUrl"])
	if statusURL == "" {
		return "", "", 0, errors.New("TubeAPI no devolvió la URL de progreso")
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(statusURL))
	title := jtext(init["title"])
	duration := numf(init, "duration")
	for i := 0; i < 30; i++ {
		time.Sleep(4 * time.Second)
		data, err := tubeapiJSON(map[string]string{
			"u": encoded, "e": "p", "api_key": tubeAPIKey,
			"_": strconv.FormatInt(time.Now().UnixMilli(), 10),
		})
		if err != nil {
			continue
		}
		if jtext(data["status"]) == "completed" && jtext(data["downloadUrl"]) != "" {
			return jtext(data["downloadUrl"]), firstText(jtext(data["title"]), title), firstFloat(numf(data, "duration"), duration), nil
		}
	}
	return "", "", 0, errors.New("TubeAPI tardó demasiado en convertir ese video")
}

func firstFloat(values ...float64) float64 {
	for _, v := range values {
		if v != 0 {
			return v
		}
	}
	return 0
}

// ─────────────────────────── Comandos: IA ───────────────────────────

func (c *msgCtx) cmdDeepSeek() {
	prompt, ok := c.needArg("deepseek")
	if !ok {
		return
	}
	presence(c.client, c.chat, types.ChatPresenceComposing)
	res, err := yosoJSON("/api/deepseek", map[string]string{"prompt": prompt}, 180*time.Second)
	presence(c.client, c.chat, types.ChatPresencePaused)
	if err != nil {
		c.fail(err)
		return
	}
	r := jm(res)
	answer := firstText(jtext(r["answer"]), jtext(r["response"]))
	if answer == "" {
		c.reply("🤖 " + firstText(jtext(r["message"]), "La IA no devolvió respuesta."))
		return
	}
	c.reply("🤖 " + clampText(answer, 5500))
}

const (
	deepaiURL = "https://api.deepai.org/hacking_is_a_serious_crime"
	deepaiUA  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

func deepaiKey() string {
	n := int64(1e11) + rand.Int64N(int64(9e11))
	sum := md5.Sum([]byte(deepaiUA + strconv.FormatInt(n, 10)))
	return "tryit-" + strconv.FormatInt(n, 10) + "-" + hex.EncodeToString(sum[:])
}

func (c *msgCtx) cmdDeepAI() {
	prompt, ok := c.needArg("deepai")
	if !ok {
		return
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fields := map[string]string{
		"chat_style":       "chat",
		"language":         "es",
		"chatHistory":      fmt.Sprintf(`[{"role":"user","content":%q}]`, prompt),
		"model":            "standard",
		"session_uuid":     fmt.Sprintf("%x", md5.Sum([]byte(prompt+time.Now().String()))),
		"hacker_is_stinky": "very_stinky",
	}
	for k, v := range fields {
		_ = w.WriteField(k, v)
	}
	_ = w.Close()

	presence(c.client, c.chat, types.ChatPresenceComposing)
	status, body, _, err := doRequest(http.MethodPost, deepaiURL, map[string]string{
		"api-key":      deepaiKey(),
		"User-Agent":   deepaiUA,
		"Origin":       "https://deepai.org",
		"Referer":      "https://deepai.org/chat",
		"Content-Type": w.FormDataContentType(),
		"Accept":       "text/plain,*/*",
	}, buf.Bytes(), 120*time.Second)
	presence(c.client, c.chat, types.ChatPresencePaused)
	if err != nil {
		c.fail(err)
		return
	}
	text := strings.TrimSpace(string(body))
	if status != http.StatusOK {
		c.reply(fmt.Sprintf("❌ DeepAI respondió HTTP %d. %s", status, clampText(text, 200)))
		return
	}
	if text == "" {
		c.reply("🌀 DeepAI no devolvió ninguna respuesta.")
		return
	}
	c.reply("🌀 " + clampText(text, 5500))
}

var humanizeTones = map[string]string{
	"estandar": "standard", "estándar": "standard", "simple": "simple", "fluido": "flowing",
	"informal": "informal", "formal": "formal", "academico": "academic", "académico": "academic",
	"expandir": "expand", "acortar": "shorten", "libre": "free",
}

func (c *msgCtx) cmdHumanizar() {
	raw, ok := c.needArg("humanizar")
	if !ok {
		return
	}
	style := "standard"
	text := raw
	if parts := strings.SplitN(raw, " ", 2); len(parts) == 2 {
		if st, found := humanizeTones[strings.ToLower(parts[0])]; found {
			style = st
			text = parts[1]
		}
	}
	text = strings.TrimSpace(text)
	if text == "" {
		c.reply("✍️ Escríbeme el texto que quieres humanizar.")
		return
	}
	if len(text) > 4000 {
		c.reply("✍️ El texto es muy largo; mándame menos de 4000 caracteres.")
		return
	}
	payload := map[string]any{
		"test_allultra": nil, "text": text, "trialNumber": 0, "alg": 0,
		"sessionId": fmt.Sprintf("%x", time.Now().UnixNano())[:26], "keywords": []string{},
		"style": style, "isLogged": false, "ultra": false, "mode": "balanced",
		"isSample": false, "visibleWords": 200,
	}
	body, _ := json.Marshal(payload)
	last := ""
	for attempt := 0; attempt < 3; attempt++ {
		status, data, _, err := doRequest(http.MethodPost, "https://www.humanizeai.pro/api/process", map[string]string{
			"Content-Type": "application/json",
			"Origin":       "https://www.humanizeai.pro",
			"Referer":      "https://www.humanizeai.pro/",
			"Accept":       "application/json",
		}, body, 60*time.Second)
		if err != nil {
			last = err.Error()
			time.Sleep(time.Duration(attempt+1) * 1500 * time.Millisecond)
			continue
		}
		if status == http.StatusOK {
			var parsed map[string]any
			if json.Unmarshal(data, &parsed) != nil {
				c.reply("❌ HumanizeAI devolvió algo que no es JSON.")
				return
			}
			results := ja(parsed["result"])
			if len(results) > 0 {
				out := strings.TrimSpace(jtext(jm(results[len(results)-1])["text"]))
				if out != "" {
					c.reply("✍️ Texto humanizado:\n\n" + clampText(out, 5500))
					return
				}
			}
			c.reply("❌ HumanizeAI no devolvió ningún texto.")
			return
		}
		last = fmt.Sprintf("HTTP %d", status)
		time.Sleep(time.Duration(attempt+1) * 1500 * time.Millisecond)
	}
	c.reply("❌ HumanizeAI no respondió bien (" + last + ").")
}

func (c *msgCtx) cmdTTS() {
	text, ok := c.needArg("tts")
	if !ok {
		return
	}
	if len(text) > 500 {
		c.reply("🔊 El texto es muy largo; mándame menos de 500 caracteres.")
		return
	}
	c.reply("🔊 Generando la voz...")
	data, err := yosoBytes("/api/tts", map[string]string{"text": text, "lang": "es"}, 150*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	if err := c.sendAudioFile(data, dlInfo{title: clampText(text, 60)}); err != nil {
		c.fail(err)
	}
}

func (c *msgCtx) cmdBrat() {
	text, ok := c.needArg("brat")
	if !ok {
		return
	}
	data, err := yosoBytes("/api/brat", map[string]string{"text": text, "color": "verde"}, 120*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	if err := c.sendMediaItem(mediaItem{data: data, mime: http.DetectContentType(data), caption: clampText(text, 200)}); err != nil {
		c.fail(err)
	}
}

func (c *msgCtx) cmdBratVid() {
	text, ok := c.needArg("bratvid")
	if !ok {
		return
	}
	c.reply("🎬 Generando el video...")
	data, err := yosoBytes("/api/bratvid", map[string]string{"text": text, "theme": "white", "format": "mp4"}, 240*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	if err := c.sendMediaItem(mediaItem{data: data, video: true, mime: "video/mp4", caption: clampText(text, 200)}); err != nil {
		c.fail(err)
	}
}

func (c *msgCtx) cmdBanner() {
	text, ok := c.needArg("banner")
	if !ok {
		return
	}
	params := map[string]string{
		"width": "1000", "height": "500",
		"backgroundUrl": "https://picsum.photos/1000/500",
		"profileUrl":    "https://ui-avatars.com/api/?size=200&name=" + url.QueryEscape(text),
		"profileSize":   "200", "profileX": "500", "profileY": "200",
		"text1": text, "text1X": "500", "text1Y": "350",
	}
	c.reply("🖼 Generando el banner...")
	data, err := yosoBytes("/api/image/welcome-banner", params, 180*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	if err := c.sendMediaItem(mediaItem{data: data, mime: http.DetectContentType(data), caption: "🖼 Tu banner"}); err != nil {
		c.fail(err)
	}
}

func (c *msgCtx) cmdCumple() {
	parts := strings.Fields(strings.TrimSpace(c.args))
	if len(parts) < 3 {
		c.reply("Uso: " + c.app.findCommand("cumple").usage + "\nEjemplo: .cumple Juan 25 10/08/2026")
		return
	}
	name, age, date := parts[0], parts[1], parts[2]
	if _, err := strconv.Atoi(age); err != nil {
		c.reply("🎂 La edad tiene que ser un número, ej. 25.")
		return
	}
	data, err := yosoBytes("/api/birthday", map[string]string{"name": name, "age": age, "date": date}, 180*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	caption := fmt.Sprintf("🎂 %s, %s años", name, age)
	if err := c.sendMediaItem(mediaItem{data: data, mime: http.DetectContentType(data), caption: caption}); err != nil {
		c.fail(err)
	}
}

func (c *msgCtx) cmdNivel() {
	parts := strings.Fields(strings.TrimSpace(c.args))
	if len(parts) < 4 {
		c.reply("Uso: " + c.app.findCommand("nivel").usage + "\nEjemplo: .nivel Andrés 50 7500 10000")
		return
	}
	n := len(parts)
	name := strings.Join(parts[:n-3], " ")
	level, xp, maxXP := parts[n-3], parts[n-2], parts[n-1]
	for _, v := range []string{level, xp, maxXP} {
		if _, err := strconv.Atoi(v); err != nil {
			c.reply("🏅 Nivel, XP y XP máximo tienen que ser números.")
			return
		}
	}
	data, err := yosoBytes("/api/levelcard", map[string]string{"name": name, "level": level, "xp": xp, "maxXp": maxXP}, 180*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	caption := fmt.Sprintf("🏅 %s · nivel %s", name, level)
	if err := c.sendMediaItem(mediaItem{data: data, mime: http.DetectContentType(data), caption: caption}); err != nil {
		c.fail(err)
	}
}

func (c *msgCtx) cmdAPIStatus() {
	res, err := yosoJSON("/api/auth/status", nil, 60*time.Second)
	if err != nil {
		c.fail(err)
		return
	}
	r := jm(res)
	system := jm(r["system"])
	user := jm(r["user_data"])
	online := "no"
	if b, _ := system["online"].(bool); b {
		online = "sí"
	}
	c.reply(fmt.Sprintf("🧩 %s — %s\n🟢 En línea: %s\n👤 Usuario: %s\n📊 Peticiones: %s/%s\n✅ Quedan: %s",
		firstText(jtext(r["api_name"]), "YOSOYYO API"), firstText(jtext(r["creator"]), "?"), online,
		firstText(jtext(user["username"]), "?"), jtext(user["daily_requests_used"]),
		jtext(user["daily_limit"]), jtext(user["remaining_requests"])))
}

// ─────────────────────────── Comandos: consultas ───────────────────────────

func geocodeCity(name string) (float64, float64, string, error) {
	var geo geoResult
	u := "https://geocoding-api.open-meteo.com/v1/search?count=1&language=es&format=json&name=" + url.QueryEscape(name)
	if err := httpGetJSON(u, &geo); err != nil {
		return 0, 0, "", err
	}
	if len(geo.Results) == 0 {
		return 0, 0, "", errors.New("no encontré la ciudad «" + name + "»")
	}
	g := geo.Results[0]
	place := g.Name
	if g.Country != "" {
		place += ", " + g.Country
	}
	return g.Latitude, g.Longitude, place, nil
}

func (c *msgCtx) cmdCripto() {
	q, ok := c.needArg("cripto")
	if !ok {
		return
	}
	search, err := getMap("https://api.coingecko.com/api/v3/search?query=" + url.QueryEscape(q))
	if err != nil {
		c.fail(err)
		return
	}
	coins := ja(search["coins"])
	if len(coins) == 0 {
		c.reply("🪙 No encontré la criptomoneda «" + clampText(q, 60) + "».")
		return
	}
	coin := jm(coins[0])
	id := jtext(coin["id"])
	prices, err := getMap("https://api.coingecko.com/api/v3/simple/price?ids=" + url.QueryEscape(id) +
		"&vs_currencies=usd,eur&include_24hr_change=true&include_last_updated_at=true")
	if err != nil {
		c.fail(err)
		return
	}
	data := jm(prices[id])
	if len(data) == 0 {
		c.reply("🪙 CoinGecko no devolvió el precio ahora mismo.")
		return
	}
	change := numf(data, "usd_24h_change")
	arrow := "📈"
	if change < 0 {
		arrow = "📉"
	}
	stamp := ""
	if ts := numf(data, "last_updated_at"); ts > 0 {
		stamp = time.Unix(int64(ts), 0).UTC().Format("02/01 15:04 UTC")
	}
	c.reply(fmt.Sprintf("🪙 %s (%s)\n💵 $%.2f\n💶 €%.2f\n%s 24 h: %+.2f%%\n🕒 %s",
		jtext(coin["name"]), strings.ToUpper(jtext(coin["symbol"])), numf(data, "usd"), numf(data, "eur"), arrow, change, stamp))
}

func (c *msgCtx) cmdDivisa() {
	args := strings.Fields(strings.TrimSpace(c.args))
	if len(args) < 2 {
		c.reply("Uso: " + c.app.findCommand("divisa").usage + "\nEjemplo: .divisa 100 USD EUR")
		return
	}
	amount := 1.0
	if f, err := strconv.ParseFloat(strings.ReplaceAll(args[0], ",", "."), 64); err == nil {
		amount = f
		args = args[1:]
	}
	if len(args) < 2 {
		c.reply("💱 Me faltan las monedas: .divisa 100 USD EUR")
		return
	}
	source, target := strings.ToUpper(args[0]), strings.ToUpper(args[1])
	data, err := getMap("https://open.er-api.com/v6/latest/" + url.QueryEscape(source))
	if err != nil {
		c.fail(err)
		return
	}
	if jtext(data["result"]) != "success" {
		c.reply("💱 No conozco la moneda «" + source + "». Usa códigos como USD, EUR, COP…")
		return
	}
	rates := jm(data["rates"])
	rate, exists := rates[target].(float64)
	if !exists {
		c.reply("💱 No conozco la moneda «" + target + "». Usa códigos como USD, EUR, COP…")
		return
	}
	c.reply(fmt.Sprintf("💱 %.2f %s = %.2f %s\n1 %s = %.4f %s\nActualizado: %s",
		amount, source, amount*rate, target, source, rate, target, jtext(data["time_last_update_utc"])))
}

func (c *msgCtx) cmdSismos() {
	data, err := getMap("https://earthquake.usgs.gov/earthquakes/feed/v1.0/summary/2.5_day.geojson")
	if err != nil {
		c.fail(err)
		return
	}
	features := ja(data["features"])
	if len(features) == 0 {
		c.reply("🌎 No hay sismos de magnitud 2.5 o más en las últimas 24 horas.")
		return
	}
	sort.SliceStable(features, func(i, j int) bool {
		return numf(jm(jm(features[i])["properties"]), "mag") < numf(jm(jm(features[j])["properties"]), "mag")
	})
	lines := []string{"🌎 Sismos más fuertes (24 h, magnitud 2.5+):"}
	for i, f := range features {
		if i >= 5 {
			break
		}
		props := jm(jm(f)["properties"])
		stamp := "?"
		if ms := numf(props, "time"); ms > 0 {
			stamp = time.UnixMilli(int64(ms)).UTC().Format("02/01 15:04 UTC")
		}
		lines = append(lines, fmt.Sprintf("• M%.1f — %s\n  %s", numf(props, "mag"), firstText(jtext(props["place"]), "sin lugar"), stamp))
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3000))
}

func (c *msgCtx) cmdPokemon() {
	name, ok := c.needArg("pokemon")
	if !ok {
		return
	}
	clean := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(name), " ", "-"))
	data, err := getMap("https://pokeapi.co/api/v2/pokemon/" + url.PathEscape(clean))
	if err != nil || len(data) == 0 {
		c.reply("⚡ No encontré el Pokémon «" + clampText(name, 40) + "». Revisa cómo se escribe.")
		return
	}
	var types []string
	for _, t := range ja(data["types"]) {
		if n := jtext(jm(jm(t)["type"])["name"]); n != "" {
			types = append(types, n)
		}
	}
	stats := map[string]int{}
	for _, s := range ja(data["stats"]) {
		entry := jm(s)
		stats[jtext(jm(entry["stat"])["name"])] = int(numf(entry, "base_stat"))
	}
	lines := fmt.Sprintf("⚡ #%s %s\n🧬 Tipo: %s\n📏 %.1f m  •  ⚖️ %.1f kg\n❤️ PS %d  •  ⚔️ ATQ %d  •  🛡 DEF %d  •  💨 VEL %d",
		jtext(data["id"]), titleCase(strings.ReplaceAll(jtext(data["name"]), "-", " ")),
		firstText(strings.Join(types, ", "), "?"), numf(data, "height")/10, numf(data, "weight")/10,
		stats["hp"], stats["attack"], stats["defense"], stats["speed"])
	sprites := jm(data["sprites"])
	art := jm(jm(sprites["other"])["official-artwork"])
	image := firstText(jtext(art["front_default"]), jtext(sprites["front_default"]))
	if image != "" {
		if err := c.sendImageURL(image, clampText(lines, 900)); err == nil {
			return
		}
	}
	c.reply(lines)
}

func (c *msgCtx) cmdGithub() {
	user, ok := c.needArg("github")
	if !ok {
		return
	}
	data, err := getMap("https://api.github.com/users/" + url.PathEscape(strings.TrimSpace(user)))
	if err != nil || jtext(data["login"]) == "" {
		c.reply("🐙 No encontré el usuario «" + clampText(user, 40) + "» en GitHub.")
		return
	}
	login := jtext(data["login"])
	lines := []string{fmt.Sprintf("🐙 %s (@%s)", firstText(jtext(data["name"]), login), login)}
	if bio := jtext(data["bio"]); bio != "" {
		lines = append(lines, "📝 "+bio)
	}
	lines = append(lines, fmt.Sprintf("📦 %s repos  •  👥 %s seguidores  •  ➡️ %s siguiendo",
		jtext(data["public_repos"]), jtext(data["followers"]), jtext(data["following"])))
	if loc := jtext(data["location"]); loc != "" {
		lines = append(lines, "📍 "+loc)
	}
	if created := jtext(data["created_at"]); len(created) >= 10 {
		lines = append(lines, "📅 En GitHub desde "+created[:10])
	}
	if repos, err := fetchJSONAny("https://api.github.com/users/"+url.PathEscape(login)+"/repos?sort=updated&per_page=3", nil); err == nil {
		if list := ja(repos); len(list) > 0 {
			lines = append(lines, "\n🕒 Repos actualizados:")
			for i, r := range list {
				if i >= 3 {
					break
				}
				repo := jm(r)
				lines = append(lines, fmt.Sprintf("• %s ⭐%s\n  %s", jtext(repo["name"]), jtext(repo["stargazers_count"]), jtext(repo["html_url"])))
			}
		}
	}
	lines = append(lines, "\n🔗 "+jtext(data["html_url"]))
	c.reply(clampText(strings.Join(lines, "\n"), 3000))
}

func (c *msgCtx) cmdIP() {
	q := strings.TrimSpace(c.args)
	q = strings.TrimPrefix(strings.TrimPrefix(q, "https://"), "http://")
	q = strings.Trim(q, "/")
	u := "http://ip-api.com/json/" + url.PathEscape(q) + "?fields=status,message,country,regionName,city,isp,org,as,query,timezone,lat,lon&lang=es"
	data, err := getMap(u)
	if err != nil {
		c.fail(err)
		return
	}
	if jtext(data["status"]) != "success" {
		c.reply("🌐 No pude consultar esa IP: " + firstText(jtext(data["message"]), "dirección no válida"))
		return
	}
	place := strings.Join(nonEmpty(jtext(data["city"]), jtext(data["regionName"]), jtext(data["country"])), ", ")
	lines := []string{"🌐 IP: " + jtext(data["query"]), "📍 " + place,
		"🏢 " + firstText(jtext(data["isp"]), jtext(data["org"]), "?"),
		"🕒 Zona horaria: " + jtext(data["timezone"])}
	if as := jtext(data["as"]); as != "" {
		lines = append(lines, "🔗 "+as)
	}
	if lat, exists := data["lat"].(float64); exists {
		lines = append(lines, fmt.Sprintf("🗺 https://www.openstreetmap.org/?mlat=%.4f&mlon=%.4f", lat, numf(data, "lon")))
	}
	c.reply(strings.Join(lines, "\n"))
}

func nonEmpty(values ...string) []string {
	var out []string
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	return out
}

func (c *msgCtx) cmdDNS() {
	args := strings.Fields(strings.TrimSpace(c.args))
	if len(args) == 0 {
		c.reply("Uso: " + c.app.findCommand("dns").usage + "\nEjemplo: .dns github.com MX")
		return
	}
	domain := args[0]
	record := "A"
	if len(args) > 1 {
		record = strings.ToUpper(args[1])
	}
	valid := map[string]bool{"A": true, "AAAA": true, "MX": true, "TXT": true, "NS": true, "CNAME": true, "SOA": true, "PTR": true, "SRV": true, "CAA": true}
	if !valid[record] {
		c.reply("🧭 Tipo no soportado. Usa: A, AAAA, MX, TXT, NS, CNAME, SOA, PTR, SRV o CAA.")
		return
	}
	data, err := getMap("https://dns.google/resolve?name=" + url.QueryEscape(domain) + "&type=" + record)
	if err != nil {
		c.fail(err)
		return
	}
	statusNames := map[float64]string{0: "NOERROR", 1: "FORMERR", 2: "SERVFAIL", 3: "NXDOMAIN", 5: "REFUSED"}
	status := firstText(statusNames[numf(data, "Status")], fmt.Sprintf("error %s", jtext(data["Status"])))
	lines := []string{"🧭 " + domain + " — registro " + record, "Estado: " + status}
	answers := ja(data["Answer"])
	if len(answers) == 0 {
		lines = append(lines, "Sin registros de ese tipo.")
	}
	for i, a := range answers {
		if i >= 12 {
			break
		}
		entry := jm(a)
		lines = append(lines, fmt.Sprintf("• %s  (TTL %s)", jtext(entry["data"]), jtext(entry["TTL"])))
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3000))
}

func cleanDomain(value string) string {
	d := strings.ToLower(strings.TrimSpace(value))
	if i := strings.Index(d, "://"); i >= 0 {
		d = d[i+3:]
	}
	d = strings.Split(d, "/")[0]
	if i := strings.LastIndex(d, "@"); i >= 0 {
		d = d[i+1:]
	}
	d = strings.Split(d, ":")[0]
	return strings.TrimPrefix(d, "www.")
}

func (c *msgCtx) cmdWhois() {
	domain, ok := c.needArg("whois")
	if !ok {
		return
	}
	domain = cleanDomain(domain)
	data, err := getMap("https://rdap.org/domain/" + url.PathEscape(domain))
	if err != nil || (jtext(data["ldhName"]) == "" && jtext(data["handle"]) == "") {
		c.reply("🔎 No hay datos RDAP para «" + clampText(domain, 60) + "». Prueba con el dominio sin http ni rutas.")
		return
	}
	lines := []string{"🔎 " + firstText(jtext(data["ldhName"]), domain)}
	events := map[string]string{}
	for _, e := range ja(data["events"]) {
		entry := jm(e)
		stamp := jtext(entry["eventDate"])
		if len(stamp) > 10 {
			stamp = stamp[:10]
		}
		events[jtext(entry["eventAction"])] = stamp
	}
	for _, pair := range [][2]string{{"Creado", "registration"}, {"Caduca", "expiration"}, {"Actualizado", "last changed"}} {
		if v := events[pair[1]]; v != "" {
			lines = append(lines, "📅 "+pair[0]+": "+v)
		}
	}
	var servers []string
	for _, n := range ja(data["nameservers"]) {
		if s := strings.ToLower(jtext(jm(n)["ldhName"])); s != "" {
			servers = append(servers, s)
		}
	}
	if len(servers) > 0 {
		if len(servers) > 6 {
			servers = servers[:6]
		}
		lines = append(lines, "🌐 Nameservers: "+strings.Join(servers, ", "))
	}
	if statuses := strList(data["status"]); len(statuses) > 0 {
		if len(statuses) > 4 {
			statuses = statuses[:4]
		}
		lines = append(lines, "⚙️ Estado: "+strings.Join(statuses, ", "))
	}
	lines = append(lines, "🔗 https://rdap.org/domain/"+domain)
	c.reply(clampText(strings.Join(lines, "\n"), 3000))
}

func (c *msgCtx) cmdNASA() {
	topic := strings.TrimSpace(c.args)
	if topic != "" {
		data, err := getMap(buildURL("https://images-api.nasa.gov/search", map[string]string{"q": topic, "media_type": "image", "page_size": "3"}))
		if err != nil {
			c.fail(err)
			return
		}
		items := ja(jm(jm(data["collection"])["items"]))
		if len(items) == 0 {
			c.reply("🚀 La NASA no tiene imágenes de «" + clampText(topic, 60) + "».")
			return
		}
		lines := []string{"🚀 NASA — imágenes de «" + topic + "»", ""}
		image := ""
		for i, it := range items {
			if i >= 3 {
				break
			}
			entry := jm(it)
			info := jm(ja(entry["data"])[0])
			lines = append(lines, fmt.Sprintf("• %s (%s)", firstText(jtext(info["title"]), "Sin título"), firstN(jtext(info["date_created"]), 10)))
			if id := jtext(info["nasa_id"]); id != "" {
				lines = append(lines, "  https://images.nasa.gov/details/"+id)
			}
			if image == "" {
				if links := ja(entry["links"]); len(links) > 0 {
					image = jtext(jm(links[0])["href"])
				}
			}
		}
		c.sendWithOptionalImage(strings.Join(lines, "\n"), image)
		return
	}

	day := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	data, err := getMap(buildURL("https://api.nasa.gov/planetary/apod", map[string]string{"api_key": "DEMO_KEY", "date": day}))
	if err != nil {
		c.fail(err)
		return
	}
	if jtext(data["media_type"]) != "image" {
		c.reply("🚀 Hoy la NASA publicó un video. Prueba `.nasa <tema>` para ver imágenes.")
		return
	}
	lines := []string{fmt.Sprintf("🚀 %s (%s)", jtext(data["title"]), jtext(data["date"])), "", clampText(strings.TrimSpace(jtext(data["explanation"])), 900)}
	if cr := jtext(data["copyright"]); cr != "" {
		lines = append(lines, "\n📸 "+cr)
	}
	if link := firstText(jtext(data["hdurl"]), jtext(data["url"])); link != "" {
		lines = append(lines, "\n🔗 "+link)
	}
	c.sendWithOptionalImage(strings.Join(lines, "\n"), jtext(data["url"]))
}

func firstN(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func (c *msgCtx) sendWithOptionalImage(text, image string) {
	if image != "" {
		if err := c.sendImageURL(image, clampText(text, 900)); err == nil {
			return
		}
	}
	c.reply(clampText(text, 4000))
}

func (c *msgCtx) cmdReceta() { c.cook(true) }

func (c *msgCtx) cmdTrago() { c.cook(false) }

func (c *msgCtx) cook(meal bool) {
	q := strings.TrimSpace(c.args)
	base, listKey, nameKey, category, area := "https://www.themealdb.com/api/json/v1/1", "meals", "strMeal", "strCategory", "strArea"
	if !meal {
		base, listKey, nameKey, category, area = "https://www.thecocktaildb.com/api/json/v1/1", "drinks", "strDrink", "strCategory", "strAlcoholic"
	}
	u := base + "/random.php"
	if q != "" {
		u = base + "/search.php?s=" + url.QueryEscape(q)
	}
	data, err := getMap(u)
	if err != nil {
		c.fail(err)
		return
	}
	items := ja(data[listKey])
	if len(items) == 0 {
		c.reply("🍽 No encontré «" + clampText(q, 40) + "». Prueba con un plato o ingrediente en inglés (chicken, rice, pasta…).")
		return
	}
	item := jm(items[0])
	var ingredients []string
	for i := 1; i <= 20; i++ {
		name := strings.TrimSpace(jtext(item[fmt.Sprintf("strIngredient%d", i)]))
		measure := strings.TrimSpace(jtext(item[fmt.Sprintf("strMeasure%d", i)]))
		if name != "" {
			ingredients = append(ingredients, strings.TrimSpace(measure+" "+name))
		}
	}
	if len(ingredients) > 15 {
		ingredients = ingredients[:15]
	}
	emoji := "🍲"
	if !meal {
		emoji = "🍹"
	}
	lines := []string{emoji + " " + jtext(item[nameKey]),
		"🏷 " + firstText(jtext(item[category]), "?") + "  •  🌎 " + firstText(jtext(item[area]), "?"),
		"", "🧺 Ingredientes:"}
	for _, ing := range ingredients {
		lines = append(lines, "• "+ing)
	}
	lines = append(lines, "", "👩‍🍳 Preparación:", clampText(strings.TrimSpace(jtext(item["strInstructions"])), 1200))
	if src := firstText(jtext(item["strSource"]), jtext(item["strYoutube"])); src != "" {
		lines = append(lines, "\n🔗 "+src)
	}
	c.sendWithOptionalImage(strings.Join(lines, "\n"), jtext(item[nameKey+"Thumb"]))
}

func (c *msgCtx) cmdSerie() {
	title, ok := c.needArg("serie")
	if !ok {
		return
	}
	res, err := fetchJSONAny("https://api.tvmaze.com/search/shows?q="+url.QueryEscape(title), nil)
	if err != nil {
		c.fail(err)
		return
	}
	list := ja(res)
	if len(list) == 0 {
		c.reply("📺 No encontré la serie «" + clampText(title, 60) + "».")
		return
	}
	show := jm(jm(list[0])["show"])
	network := firstText(jtext(jm(show["network"])["name"]), jtext(jm(show["webChannel"])["name"]), "?")
	rating := numf(jm(show["rating"]), "average")
	lines := []string{"📺 " + jtext(show["name"]),
		"🏷 " + firstText(strings.Join(strList(show["genres"]), ", "), "sin género") + "  •  📡 " + network,
		fmt.Sprintf("📅 %s → %s  •  ⭐ %.1f/10", firstText(jtext(show["premiered"]), "?"), firstText(jtext(show["ended"]), "en emisión"), rating),
		"📆 Estado: " + firstText(jtext(show["status"]), "?"),
		"", clampText(stripTags(jtext(show["summary"])), 900),
		"\n🔗 " + jtext(show["url"])}
	c.sendWithOptionalImage(strings.Join(lines, "\n"), jtext(jm(show["image"])["medium"]))
}

func stripTags(s string) string {
	return strings.TrimSpace(htmlReplacer.Replace(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(s, "")))
}

const anilistQuery = `query ($search: String) {
  Media(search: $search, type: ANIME) {
    title { romaji english }
    format status episodes averageScore genres
    description(asHtml: false)
    siteUrl
    coverImage { large }
  }
}`

func (c *msgCtx) cmdAnime() {
	title, ok := c.needArg("anime")
	if !ok {
		return
	}
	body, _ := json.Marshal(map[string]any{"query": anilistQuery, "variables": map[string]string{"search": title}})
	status, data, _, err := doRequest(http.MethodPost, "https://graphql.anilist.co", map[string]string{
		"Content-Type": "application/json", "Accept": "application/json",
	}, body, 60*time.Second)
	if err != nil || status != http.StatusOK {
		c.reply("🍥 No pude consultar AniList ahora mismo.")
		return
	}
	var parsed map[string]any
	if json.Unmarshal(data, &parsed) != nil {
		c.reply("🍥 AniList devolvió una respuesta inesperada.")
		return
	}
	media := jm(jm(parsed["data"])["Media"])
	if len(media) == 0 {
		c.reply("🍥 No encontré el anime «" + clampText(title, 60) + "».")
		return
	}
	names := jm(media["title"])
	heading := firstText(jtext(names["romaji"]), title)
	if en := jtext(names["english"]); en != "" {
		heading += " (" + en + ")"
	}
	lines := []string{"🍥 " + heading,
		fmt.Sprintf("📺 %s  •  📆 %s  •  🎞 %s episodios", firstText(jtext(media["format"]), "?"), firstText(jtext(media["status"]), "?"), jtext(media["episodes"])),
		fmt.Sprintf("⭐ %s/100  •  🏷 %s", jtext(media["averageScore"]), firstText(strings.Join(strList(media["genres"]), ", "), "?")),
		"", clampText(jtext(media["description"]), 900),
		"\n🔗 " + jtext(media["siteUrl"])}
	c.sendWithOptionalImage(strings.Join(lines, "\n"), jtext(jm(media["coverImage"])["large"]))
}

func (c *msgCtx) cmdLibro() {
	title, ok := c.needArg("libro")
	if !ok {
		return
	}
	data, err := getMap("https://openlibrary.org/search.json?limit=1&q=" + url.QueryEscape(title))
	if err != nil {
		c.fail(err)
		return
	}
	docs := ja(data["docs"])
	if len(docs) == 0 {
		c.reply("📖 No encontré el libro «" + clampText(title, 60) + "» en Open Library.")
		return
	}
	book := jm(docs[0])
	authors := strings.Join(strList(book["author_name"]), ", ")
	lines := []string{"📖 " + jtext(book["title"]), "✍️ " + firstText(authors, "autor desconocido"),
		fmt.Sprintf("📅 %s  •  📄 %s páginas", firstText(jtext(book["first_publish_year"]), "?"), firstText(jtext(book["number_of_pages_median"]), "?")),
		"\n🔗 https://openlibrary.org" + jtext(book["key"])}
	cover := ""
	if id := jtext(book["cover_i"]); id != "" {
		cover = "https://covers.openlibrary.org/b/id/" + id + "-L.jpg"
	}
	c.sendWithOptionalImage(strings.Join(lines, "\n"), cover)
}

func (c *msgCtx) cmdAire() {
	city, ok := c.needArg("aire")
	if !ok {
		return
	}
	lat, lon, place, err := geocodeCity(city)
	if err != nil {
		c.fail(err)
		return
	}
	u := fmt.Sprintf("https://air-quality-api.open-meteo.com/v1/air-quality?latitude=%.4f&longitude=%.4f&current=pm2_5,pm10,ozone,nitrogen_dioxide,european_aqi,us_aqi&timezone=auto", lat, lon)
	data, err := getMap(u)
	if err != nil {
		c.fail(err)
		return
	}
	cur := jm(data["current"])
	if len(cur) == 0 {
		c.reply("🌬 No hay datos de calidad del aire para «" + clampText(city, 40) + "».")
		return
	}
	aqi := numf(cur, "european_aqi")
	label := "peligrosa ⚫"
	switch {
	case aqi <= 20:
		label = "buena 🟢"
	case aqi <= 40:
		label = "aceptable 🟡"
	case aqi <= 60:
		label = "moderada 🟠"
	case aqi <= 80:
		label = "mala 🔴"
	case aqi <= 100:
		label = "muy mala 🟣"
	}
	c.reply(fmt.Sprintf("🌬 Calidad del aire en %s\n🇪🇺 Índice europeo: %s — %s\n🇺🇸 Índice de EE. UU.: %s\n😷 PM2.5: %s µg/m³  •  PM10: %s µg/m³\n🧪 Ozono: %s µg/m³  •  NO₂: %s µg/m³\n🕒 Medido: %s",
		place, jtext(cur["european_aqi"]), label, jtext(cur["us_aqi"]), jtext(cur["pm2_5"]), jtext(cur["pm10"]), jtext(cur["ozone"]), jtext(cur["nitrogen_dioxide"]), jtext(cur["time"])))
}

func (c *msgCtx) cmdPais() {
	name, ok := c.needArg("pais")
	if !ok {
		return
	}
	var rows []any
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		res, err := fetchJSONAny("https://countriesnow.space/api/v0.1/countries/info?returns=capital,currency,flag", nil)
		if err == nil {
			rows = ja(jm(res)["data"])
			if len(rows) > 0 {
				lastErr = nil
				break
			}
			err = errors.New("la lista de países llegó vacía")
		}
		lastErr = err
		time.Sleep(time.Duration(attempt+1) * 1500 * time.Millisecond)
	}
	if len(rows) == 0 {
		c.reply("🌍 No pude leer la lista de países ahora mismo (" + firstText(textOfErr(lastErr), "sin respuesta") + "). Prueba en un minuto.")
		return
	}

	find := func(text string) map[string]any {
		needle := strings.ToLower(strings.TrimSpace(text))
		if needle == "" {
			return nil
		}
		for _, r := range rows {
			m := jm(r)
			if strings.ToLower(jtext(m["name"])) == needle {
				return m
			}
		}
		for _, r := range rows {
			m := jm(r)
			if strings.Contains(strings.ToLower(jtext(m["name"])), needle) {
				return m
			}
		}
		return nil
	}

	match := find(name)
	english := ""
	if match == nil {
		// La lista viene en inglés: «Japón», «España» o «Alemania» se traducen.
		if data, err := getMap("https://api.mymemory.translated.net/get?q=" + url.QueryEscape(name) + "&langpair=es|en"); err == nil {
			english = strings.TrimSpace(jtext(jm(data["responseData"])["translatedText"]))
			if strings.Contains(strings.ToUpper(english), "MYMEMORY") {
				english = ""
			}
			match = find(english)
		}
	}
	if match == nil {
		c.reply("🌍 No encontré el país «" + clampText(name, 50) + "». Prueba con otro nombre.")
		return
	}

	title := jtext(match["name"])
	heading := name + " (" + title + ")"
	if english == "" || strings.EqualFold(english, name) {
		heading = title
	}
	lines := []string{"🌍 " + titleCase(heading),
		"🏛 Capital: " + firstText(jtext(match["capital"]), "?"),
		"💵 Moneda: " + firstText(jtext(match["currency"]), "?")}
	page := strings.ReplaceAll(strings.TrimSpace(name), " ", "_")
	if sum, err := getMap("https://es.wikipedia.org/api/rest_v1/page/summary/" + url.PathEscape(page)); err == nil {
		if extract := strings.TrimSpace(jtext(sum["extract"])); extract != "" {
			lines = append(lines, "", clampText(extract, 800))
		}
	}
	if flag := jtext(match["flag"]); flag != "" {
		lines = append(lines, "\n🏳 "+flag)
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3000))
}

func textOfErr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func titleCase(s string) string {
	words := strings.Fields(s)
	for i, w := range words {
		if w == "" {
			continue
		}
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

func (c *msgCtx) cmdWiki() {
	q, ok := c.needArg("wiki")
	if !ok {
		return
	}
	search, err := getMap("https://es.wikipedia.org/w/api.php?action=query&list=search&format=json&srlimit=1&srsearch=" + url.QueryEscape(q))
	if err != nil {
		c.fail(err)
		return
	}
	hits := ja(jm(search["query"])["search"])
	if len(hits) == 0 {
		c.reply("📚 No encontré nada sobre «" + clampText(q, 60) + "» en Wikipedia.")
		return
	}
	title := jtext(jm(hits[0])["title"])
	page := strings.ReplaceAll(title, " ", "_")
	link := "https://es.wikipedia.org/wiki/" + url.PathEscape(page)
	extract := ""
	if sum, err := getMap("https://es.wikipedia.org/api/rest_v1/page/summary/" + url.PathEscape(page)); err == nil {
		extract = strings.TrimSpace(jtext(sum["extract"]))
		if u := jtext(jm(jm(sum["content_urls"])["desktop"])["page"]); u != "" {
			link = u
		}
	}
	c.reply("📚 " + title + "\n\n" + clampText(firstText(extract, "Artículo: "+title), 2000) + "\n\n🔗 " + link)
}

func (c *msgCtx) cmdTraducir() {
	args := strings.Fields(strings.TrimSpace(c.args))
	if len(args) < 2 {
		c.reply("Uso: " + c.app.findCommand("traducir").usage + "\nEjemplo: .traducir en hola mundo\nTambién: .traducir es>en texto en inglés")
		return
	}
	target := strings.ToLower(args[0])
	source := "es"
	text := strings.Join(args[1:], " ")
	if strings.Contains(target, ">") {
		parts := strings.SplitN(strings.ReplaceAll(target, ">", "|"), "|", 2)
		source, target = parts[0], parts[1]
	}
	source = strings.Split(strings.ReplaceAll(source, "_", "-"), "-")[0]
	target = strings.Split(strings.ReplaceAll(target, "_", "-"), "-")[0]
	if len(text) > 480 {
		c.reply("🌐 El texto es muy largo: mándame menos de 480 caracteres.")
		return
	}
	data, err := getMap("https://api.mymemory.translated.net/get?q=" + url.QueryEscape(text) + "&langpair=" + url.QueryEscape(source+"|"+target))
	if err != nil {
		c.fail(err)
		return
	}
	translated := jtext(jm(data["responseData"])["translatedText"])
	if translated == "" {
		c.reply("🌐 No pude traducir: " + firstText(jtext(data["responseDetails"]), "el servicio no devolvió traducción"))
		return
	}
	c.reply("🌐 " + source + " → " + target + "\n\n" + clampText(htmlReplacer.Replace(translated), 3500))
}

type rssFeed struct {
	Channel struct {
		Items []struct {
			Title string `xml:"title"`
			Link  string `xml:"link"`
		} `xml:"item"`
	} `xml:"channel"`
}

func (c *msgCtx) cmdNoticias() {
	feeds := [][2]string{
		{"BBC Mundo", "https://feeds.bbci.co.uk/mundo/rss.xml"},
		{"El País", "https://feeds.elpais.com/mrss-s/pages/ep/site/elpais.com/portada"},
	}
	var blocks []string
	for _, feed := range feeds {
		status, body, _, err := doRequest(http.MethodGet, feed[1], map[string]string{"Accept": "application/rss+xml,application/xml,*/*"}, nil, 30*time.Second)
		if err != nil || status != http.StatusOK {
			continue
		}
		var doc rssFeed
		if xml.Unmarshal(body, &doc) != nil {
			continue
		}
		lines := []string{"📰 " + feed[0]}
		for i, item := range doc.Channel.Items {
			if i >= 4 {
				break
			}
			if item.Title != "" {
				lines = append(lines, "• "+htmlReplacer.Replace(item.Title)+"\n  "+item.Link)
			}
		}
		if len(lines) > 1 {
			blocks = append(blocks, strings.Join(lines, "\n"))
		}
	}
	if len(blocks) == 0 {
		c.reply("📰 No pude leer los periódicos ahora mismo. Inténtalo en un rato.")
		return
	}
	c.reply(clampText(strings.Join(blocks, "\n\n"), 4000))
}

func (c *msgCtx) cmdPublicar() {
	raw, ok := c.needArg("publicar")
	if !ok {
		return
	}
	if len(raw) > 6000 {
		c.reply("📝 El texto es muy largo: mándame menos de 6000 caracteres.")
		return
	}
	title, bodyText := "Publicación del bot", raw
	if strings.Contains(raw, "|") {
		parts := strings.SplitN(raw, "|", 2)
		title, bodyText = strings.TrimSpace(parts[0]), parts[1]
	}
	res, err := yosoPostTelegraph("https://api.telegra.ph/createAccount", map[string]any{"short_name": "botgo", "author_name": botName})
	if err != nil {
		c.fail(err)
		return
	}
	token := jtext(jm(jm(res)["result"])["access_token"])
	if token == "" {
		c.reply("📝 Telegraph no me dejó publicar ahora mismo.")
		return
	}
	var content []any
	for _, line := range strings.Split(bodyText, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		content = append(content, map[string]any{"tag": "p", "children": []any{line}})
		if len(content) >= 120 {
			break
		}
	}
	if len(content) == 0 {
		c.reply("📝 No hay texto para publicar.")
		return
	}
	page, err := yosoPostTelegraph("https://api.telegra.ph/createPage", map[string]any{
		"access_token": token, "title": clampText(title, 250), "author_name": botName, "content": content,
	})
	if err != nil {
		c.fail(err)
		return
	}
	result := jm(jm(page)["result"])
	if u := jtext(result["url"]); u != "" {
		c.reply("📝 Publicado: " + u)
		return
	}
	c.reply("📝 Telegraph rechazó la publicación: " + firstText(jtext(jm(page)["error"]), "error desconocido"))
}

func yosoPostTelegraph(u string, payload map[string]any) (any, error) {
	body, _ := json.Marshal(payload)
	status, data, _, err := doRequest(http.MethodPost, u, map[string]string{"Content-Type": "application/json", "Accept": "application/json"}, body, 60*time.Second)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", status)
	}
	var out any
	if json.Unmarshal(data, &out) != nil {
		return nil, errors.New("respuesta inesperada")
	}
	return out, nil
}

func (c *msgCtx) cmdClaves() {
	ai := "sin configurar (usa DeepSeek de YOSOYYO)"
	if aiKey != "" {
		ai = "configurada (" + aiModel + ")"
	}
	c.reply("🔑 *Claves y servicios*\n\n" +
		"• YOSOYYO: `yosoyyo_free` (100 peticiones/día)\n" +
		"• TubeAPI: clave pública incluida\n" +
		"• NASA: DEMO_KEY\n" +
		"• TheMealDB / TheCocktailDB: clave `1`\n" +
		"• TheSportsDB: clave `123`\n" +
		"• IA propia: " + ai + "\n\n" +
		"El resto (CoinGecko, Wikipedia, TVMaze, PokeAPI, Open Library, etc.) no piden clave.")
}

func (c *msgCtx) cmdBuscar() {
	q := strings.ToLower(strings.TrimSpace(c.args))
	if q == "" {
		c.reply("Uso: " + c.app.findCommand("buscar").usage)
		return
	}
	var found []string
	for _, cmd := range c.app.cmds {
		if strings.Contains(strings.ToLower(cmd.name), q) || strings.Contains(strings.ToLower(cmd.desc), q) || strings.Contains(strings.ToLower(cmd.cat), q) {
			found = append(found, string(prefixes[0])+cmd.name+" — "+cmd.desc)
			if len(found) >= 12 {
				break
			}
		}
	}
	if len(found) == 0 {
		c.reply("🔍 No encontré comandos para «" + clampText(q, 50) + "».")
		return
	}
	c.reply("🔍 Comandos para «" + q + "»:\n\n" + strings.Join(found, "\n"))
}

func (c *msgCtx) cmdInfo() {
	kind := "privado"
	if c.chat.Server == types.GroupServer {
		kind = "grupo"
	}
	c.reply(fmt.Sprintf("👤 *Tus datos*\n\n• Nombre: %s\n• Número: %s\n• Chat: %s\n• Tipo: %s\n• Versión: %s",
		c.info.PushName, c.sender.User, c.chat.String(), kind, botVersion))
}

func (c *msgCtx) cmdSalud() {
	c.reply(fmt.Sprintf("🩺 *Estado del bot*\n\n• Versión: %s\n• Encendido: %s\n• Goroutines: %d\n• Cola de mensajes: sin cola, respuesta inmediata\n• Descargas: sin límite de simultáneas\n• IA propia: %s",
		botVersion, formatUptime(time.Since(startTime)), runtime.NumGoroutine(),
		map[bool]string{true: "configurada", false: "DeepSeek gratis"}[aiKey != ""]))
}

func (c *msgCtx) cmdStack() {
	q, ok := c.needArg("stack")
	if !ok {
		return
	}
	u := buildURL("https://api.stackexchange.com/2.3/search/advanced", map[string]string{
		"order": "desc", "sort": "relevance", "q": q, "site": "stackoverflow", "pagesize": "3", "filter": "default",
	})
	data, err := getMap(u)
	if err != nil {
		c.fail(err)
		return
	}
	items := ja(data["items"])
	if len(items) == 0 {
		c.reply("💻 No encontré preguntas de «" + clampText(q, 60) + "» en Stack Overflow.")
		return
	}
	lines := []string{"💻 Stack Overflow — «" + q + "»", ""}
	for i, it := range items {
		if i >= 3 {
			break
		}
		item := jm(it)
		lines = append(lines, "• "+htmlReplacer.Replace(jtext(item["title"])),
			fmt.Sprintf("  👍 %s  •  ✅ %s respuestas  •  👀 %s visitas", jtext(item["score"]), jtext(item["answer_count"]), jtext(item["view_count"])),
			"  "+jtext(item["link"]))
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

func (c *msgCtx) cmdRadio() {
	q, ok := c.needArg("radio")
	if !ok {
		return
	}
	res, err := fetchJSONAny(buildURL("https://de1.api.radio-browser.info/json/stations/search", map[string]string{
		"name": q, "limit": "3", "hidebroken": "true", "order": "clickcount", "reverse": "true",
	}), nil)
	if err != nil {
		c.fail(err)
		return
	}
	stations := ja(res)
	if len(stations) == 0 {
		c.reply("📻 No encontré emisoras de «" + clampText(q, 60) + "».")
		return
	}
	lines := []string{"📻 Emisoras para «" + q + "»", ""}
	for i, s := range stations {
		if i >= 3 {
			break
		}
		st := jm(s)
		lines = append(lines, "• "+strings.TrimSpace(jtext(st["name"])))
		details := nonEmpty(jtext(st["country"]), jtext(st["bitrate"])+" kbps", jtext(st["codec"]))
		lines = append(lines, "  "+strings.Join(details, " • "))
		if stream := firstText(jtext(st["url_resolved"]), jtext(st["url"])); stream != "" {
			lines = append(lines, "  "+stream)
		}
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

func (c *msgCtx) cmdMC() {
	host, ok := c.needArg("mc")
	if !ok {
		return
	}
	data, err := getMap("https://api.mcsrvstat.us/3/" + url.PathEscape(strings.TrimSpace(host)))
	if err != nil {
		c.fail(err)
		return
	}
	if online, _ := data["online"].(bool); !online {
		c.reply("⛏ El servidor «" + clampText(host, 60) + "» está apagado, no existe o no responde.")
		return
	}
	players := jm(data["players"])
	version := jtext(data["version"])
	if v := jm(data["version"]); len(v) > 0 {
		version = jtext(v["name"])
	}
	lines := []string{"⛏ " + host + " — en línea 🟢",
		fmt.Sprintf("👥 Jugadores: %s/%s", jtext(players["online"]), jtext(players["max"])),
		"🧩 Versión: " + firstText(version, "?")}
	if motd := strings.Join(strList(jm(data["motd"])["clean"]), " "); motd != "" {
		lines = append(lines, "💬 "+motd)
	}
	c.reply(strings.Join(lines, "\n"))
}

func (c *msgCtx) cmdCarta() {
	count := 1
	if v := strings.TrimSpace(c.args); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 10 {
			c.reply("🃏 Puedo sacar entre 1 y 10 cartas.")
			return
		}
		count = n
	}
	data, err := getMap(fmt.Sprintf("https://deckofcardsapi.com/api/deck/new/draw/?count=%d", count))
	if err != nil {
		c.fail(err)
		return
	}
	cards := ja(data["cards"])
	if len(cards) == 0 {
		c.reply("🃏 La baraja no respondió. Prueba otra vez.")
		return
	}
	suits := map[string]string{"HEARTS": "♥️", "DIAMONDS": "♦️", "CLUBS": "♣️", "SPADES": "♠️"}
	values := map[string]string{"JACK": "J", "QUEEN": "Q", "KING": "K", "ACE": "A"}
	var shown []string
	for _, card := range cards {
		c := jm(card)
		value := jtext(c["value"])
		if v, ok := values[value]; ok {
			value = v
		}
		shown = append(shown, suits[jtext(c["suit"])]+" "+value)
	}
	caption := "🃏 " + strings.Join(shown, "   ")
	if err := c.sendImageURL(jtext(jm(cards[0])["image"]), caption); err != nil {
		c.reply(caption)
	}
}

func (c *msgCtx) cmdTrivia() {
	data, err := getMap("https://opentdb.com/api.php?amount=1&type=multiple&encode=url3986")
	if err != nil {
		c.fail(err)
		return
	}
	results := ja(data["results"])
	if len(results) == 0 {
		c.reply("❓ No pude sacar una pregunta. Prueba otra vez en un momento.")
		return
	}
	item := jm(results[0])
	decode := func(v any) string {
		s, err := url.QueryUnescape(jtext(v))
		if err != nil {
			return jtext(v)
		}
		return s
	}
	question := decode(item["question"])
	correct := decode(item["correct_answer"])
	options := []string{correct}
	for _, o := range ja(item["incorrect_answers"]) {
		options = append(options, decode(o))
	}
	rand.Shuffle(len(options), func(i, j int) { options[i], options[j] = options[j], options[i] })
	letters := "ABCDEF"
	lines := []string{"❓ " + question, ""}
	for i, o := range options {
		lines = append(lines, fmt.Sprintf("%c. %s", letters[i], o))
	}
	lines = append(lines, "", fmt.Sprintf("🏷 %s  •  🎚 %s", decode(item["category"]), decode(item["difficulty"])), "✅ Respuesta: "+correct)
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

func (c *msgCtx) cmdWayback() {
	u, ok := c.needArg("wayback")
	if !ok {
		return
	}
	if !strings.HasPrefix(strings.ToLower(u), "http") {
		u = "https://" + u
	}
	data, err := getMap("https://archive.org/wayback/available?url=" + url.QueryEscape(u))
	if err != nil {
		c.fail(err)
		return
	}
	snap := jm(jm(data["archived_snapshots"])["closest"])
	if available, _ := snap["available"].(bool); !available {
		c.reply("🕰 Internet Archive no tiene copia de esa página.\nPuedes guardarla en https://web.archive.org/save/" + u)
		return
	}
	stamp := jtext(snap["timestamp"])
	when := "fecha desconocida"
	if len(stamp) >= 12 {
		when = fmt.Sprintf("%s-%s-%s %s:%s", stamp[0:4], stamp[4:6], stamp[6:8], stamp[8:10], stamp[10:12])
	}
	c.reply("🕰 Copia más cercana: " + when + "\n🔗 " + jtext(snap["url"]))
}

func (c *msgCtx) cmdSol() {
	city, ok := c.needArg("sol")
	if !ok {
		return
	}
	lat, lon, place, err := geocodeCity(city)
	if err != nil {
		c.fail(err)
		return
	}
	u := fmt.Sprintf("https://api.open-meteo.com/v1/forecast?latitude=%.4f&longitude=%.4f&daily=sunrise,sunset,daylight_duration&timezone=auto&forecast_days=1", lat, lon)
	data, err := getMap(u)
	if err != nil {
		c.fail(err)
		return
	}
	daily := jm(data["daily"])
	sunrise := firstText(strList(daily["sunrise"])...)
	sunset := firstText(strList(daily["sunset"])...)
	if sunrise == "" || sunset == "" {
		c.reply("🌅 No hay datos de sol para «" + clampText(city, 40) + "».")
		return
	}
	duration := int(firstFloat(numf(daily, "daylight_duration")))
	if list := strList(daily["daylight_duration"]); len(list) > 0 {
		if f, err := strconv.ParseFloat(list[0], 64); err == nil {
			duration = int(f)
		}
	}
	if len(sunrise) > 16 {
		sunrise = sunrise[11:16]
	}
	if len(sunset) > 16 {
		sunset = sunset[11:16]
	}
	c.reply(fmt.Sprintf("🌅 %s\n☀️ Amanecer: %s\n🌇 Atardecer: %s\n⏳ Duración del día: %d h %d min",
		place, sunrise, sunset, duration/3600, (duration%3600)/60))
}

func (c *msgCtx) cmdAccion() {
	symbol, ok := c.needArg("accion")
	if !ok {
		return
	}
	data, err := getMap(buildURL("https://api.twelvedata.com/quote", map[string]string{"symbol": strings.ToUpper(symbol), "apikey": "demo"}))
	if err != nil {
		c.fail(err)
		return
	}
	if code := jtext(data["code"]); code != "" {
		c.reply("📈 Twelve Data: " + firstText(jtext(data["message"]), "no tiene datos de ese símbolo") +
			"\nCon la clave «demo» solo funcionan AAPL, BTC/USD y EUR/USD.")
		return
	}
	c.reply(fmt.Sprintf("📈 %s (%s)\n💵 %s %s\n📊 Abrió %s  •  Máx %s  •  Mín %s\n🕒 %s",
		firstText(jtext(data["name"]), symbol), firstText(jtext(data["symbol"]), strings.ToUpper(symbol)),
		jtext(data["close"]), jtext(data["currency"]), jtext(data["open"]), jtext(data["high"]), jtext(data["low"]), jtext(data["datetime"])))
}

func (c *msgCtx) cmdISS() {
	data, err := getMap("https://api.wheretheiss.at/v1/satellites/25544")
	if err != nil {
		c.fail(err)
		return
	}
	lat, lon := numf(data, "latitude"), numf(data, "longitude")
	c.reply(fmt.Sprintf("🛰 Estación Espacial Internacional\n\n📍 %.4f, %.4f\n🗺 https://www.openstreetmap.org/?mlat=%.4f&mlon=%.4f\n🚀 Altitud: %.1f km\n💨 Velocidad: %.0f km/h\n🌍 Visibilidad: %s",
		lat, lon, lat, lon, numf(data, "altitude"), numf(data, "velocity"), firstText(jtext(data["visibility"]), "?")))
}

func (c *msgCtx) cmdColor() {
	value, ok := c.needArg("color")
	if !ok {
		return
	}
	hexValue := strings.TrimPrefix(strings.TrimSpace(value), "#")
	data, err := getMap("https://www.thecolorapi.com/id?hex=" + url.QueryEscape(hexValue))
	if err != nil {
		c.fail(err)
		return
	}
	name := jm(data["name"])
	rgb := jm(data["rgb"])
	hsl := jm(data["hsl"])
	c.reply(fmt.Sprintf("🎨 #%s — %s\n\n• RGB: %s, %s, %s\n• HSL: %s, %s%%, %s%%\n• Contraste: %s",
		firstText(jtext(data["hex"]), hexValue), jtext(name["value"]),
		jtext(rgb["r"]), jtext(rgb["g"]), jtext(rgb["b"]), jtext(hsl["h"]), jtext(hsl["s"]), jtext(hsl["l"]),
		firstText(jtext(jm(data["contrast"])["value"]), "?")))
}

func (c *msgCtx) cmdNombre() {
	name, ok := c.needArg("nombre")
	if !ok {
		return
	}
	name = strings.TrimSpace(name)
	age, _ := getMap("https://api.agify.io/?name=" + url.QueryEscape(name))
	gender, _ := getMap("https://api.genderize.io/?name=" + url.QueryEscape(name))
	country, _ := getMap("https://api.nationalize.io/?name=" + url.QueryEscape(name))
	var countries []string
	for i, item := range ja(country["country"]) {
		if i >= 3 {
			break
		}
		entry := jm(item)
		countries = append(countries, fmt.Sprintf("%s (%.0f%%)", jtext(entry["country_id"]), numf(entry, "probability")*100))
	}
	c.reply(fmt.Sprintf("🔮 Nombre: %s\n\n• Edad probable: %s años\n• Género probable: %s (%.0f%%)\n• Países probables: %s",
		name, firstText(jtext(age["age"]), "?"), firstText(jtext(gender["gender"]), "?"), numf(gender, "probability")*100,
		firstText(strings.Join(countries, ", "), "?")))
}

func (c *msgCtx) cmdFeriados() {
	args := strings.Fields(strings.TrimSpace(c.args))
	if len(args) == 0 {
		c.reply("Uso: " + c.app.findCommand("feriados").usage + "\nEjemplo: .feriados CO")
		return
	}
	code := strings.ToUpper(args[0])
	year := time.Now().Year()
	if len(args) > 1 {
		if y, err := strconv.Atoi(args[1]); err == nil {
			year = y
		}
	}
	res, err := fetchJSONAny(fmt.Sprintf("https://date.nager.at/api/v3/PublicHolidays/%d/%s", year, url.PathEscape(code)), nil)
	if err != nil {
		c.reply("📅 No encontré feriados de «" + code + "» para " + strconv.Itoa(year) + ".")
		return
	}
	list := ja(res)
	if len(list) == 0 {
		c.reply("📅 No hay feriados para «" + code + "» en " + strconv.Itoa(year) + ".")
		return
	}
	lines := []string{fmt.Sprintf("📅 Feriados de %s en %d", code, year), ""}
	for i, h := range list {
		if i >= 15 {
			break
		}
		item := jm(h)
		lines = append(lines, "• "+jtext(item["date"])+" — "+jtext(item["localName"]))
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

func (c *msgCtx) cmdCerveza() {
	q, ok := c.needArg("cerveza")
	if !ok {
		return
	}
	res, err := fetchJSONAny("https://api.openbrewerydb.org/v1/breweries?per_page=3&by_name="+url.QueryEscape(q), nil)
	if err != nil {
		c.fail(err)
		return
	}
	list := ja(res)
	if len(list) == 0 {
		c.reply("🍺 No encontré cervecerías de «" + clampText(q, 50) + "».")
		return
	}
	lines := []string{"🍺 Cervecerías: " + q, ""}
	for _, b := range list {
		item := jm(b)
		lines = append(lines, "• "+jtext(item["name"]),
			"  "+strings.Join(nonEmpty(jtext(item["brewery_type"]), jtext(item["city"]), jtext(item["country"])), " • "),
			"  "+jtext(item["website_url"]))
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

func (c *msgCtx) cmdProducto() {
	code, ok := c.needArg("producto")
	if !ok {
		return
	}
	data, err := getMap("https://world.openfoodfacts.org/api/v2/product/" + url.PathEscape(strings.TrimSpace(code)) + ".json")
	if err != nil {
		c.fail(err)
		return
	}
	product := jm(data["product"])
	if jtext(data["status"]) != "1" && len(product) == 0 {
		c.reply("🛒 No encontré ese producto en Open Food Facts.")
		return
	}
	nutriments := jm(product["nutriments"])
	c.reply(fmt.Sprintf("🛒 %s\n🏷 %s\n\n🔥 %s kcal/100 g\n🧈 Grasas: %s g\n🍬 Azúcares: %s g\n🧂 Sal: %s g\n💪 Proteínas: %s g",
		firstText(jtext(product["product_name"]), "Producto"), firstText(jtext(product["brands"]), "?"),
		jtext(nutriments["energy-kcal_100g"]), jtext(nutriments["fat_100g"]), jtext(nutriments["sugars_100g"]),
		jtext(nutriments["salt_100g"]), jtext(nutriments["proteins_100g"])))
}

func (c *msgCtx) cmdMusica() {
	q, ok := c.needArg("musica")
	if !ok {
		return
	}
	data, err := getMap(buildURL("https://musicbrainz.org/ws/2/artist/", map[string]string{"query": q, "fmt": "json", "limit": "3"}))
	if err != nil {
		c.fail(err)
		return
	}
	artists := ja(data["artists"])
	if len(artists) == 0 {
		c.reply("🎵 No encontré artistas de «" + clampText(q, 50) + "» en MusicBrainz.")
		return
	}
	lines := []string{"🎵 MusicBrainz: " + q, ""}
	for i, a := range artists {
		if i >= 3 {
			break
		}
		artist := jm(a)
		lines = append(lines, "• "+jtext(artist["name"]))
		if kind := jtext(artist["type"]); kind != "" {
			lines = append(lines, "  🏷 "+kind+"  •  🌍 "+firstText(jtext(artist["country"]), "?"))
		}
		lines = append(lines, "  https://musicbrainz.org/artist/"+jtext(artist["id"]))
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

func (c *msgCtx) cmdLetra() {
	raw, ok := c.needArg("letra")
	if !ok {
		return
	}

	// LRCLIB primero: es rápido, no pide clave y entiende una búsqueda libre.
	if head, lyrics, ok := lrclibLyrics(raw); ok {
		c.sendLongText(head + "\n\n" + lyrics)
		return
	}

	parts := strings.SplitN(raw, "-", 2)
	if len(parts) < 2 {
		c.reply("Uso: " + c.app.findCommand("letra").usage + "\nEjemplo: .letra Coldplay - Yellow")
		return
	}
	artist, title := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])

	// Musixmatch primero: su catálogo es más amplio y trae la letra completa.
	if mTitle, mArtist, plain, _, err := mxmFindLyrics(title, artist); err == nil && strings.TrimSpace(plain) != "" {
		c.reply("🎤 " + firstText(mArtist, artist) + " — " + firstText(mTitle, title) + "\n\n" + clampText(plain, 3800))
		return
	}

	if data, err := getMap("https://api.lyrics.ovh/v1/" + url.PathEscape(artist) + "/" + url.PathEscape(title)); err == nil {
		if lyrics := strings.TrimSpace(jtext(data["lyrics"])); lyrics != "" {
			c.reply("🎤 " + artist + " — " + title + "\n\n" + clampText(lyrics, 3800))
			return
		}
	}

	// Respaldo: buscador de letras de la API de YOSOYYO.
	res, err := yosoJSON("/api/lyrics", map[string]string{"q": artist + " " + title}, 90*time.Second)
	if err == nil {
		found := jm(res)
		lyrics := strings.TrimSpace(jtext(found["lyrics"]))
		if lyrics != "" {
			name := firstText(jtext(found["title"]), title)
			who := firstText(jtext(found["artist"]), artist)
			c.reply("🎤 " + who + " — " + name + "\n\n" + clampText(lyrics, 3800))
			return
		}
	}
	c.reply("🎤 No encontré la letra de «" + title + "» de " + artist + ".")
}

func (c *msgCtx) cmdDeporte() {
	q, ok := c.needArg("deporte")
	if !ok {
		return
	}
	data, err := getMap(buildURL("https://www.thesportsdb.com/api/v1/json/123/searchteams.php", map[string]string{"t": q}))
	if err != nil {
		c.fail(err)
		return
	}
	teams := ja(data["teams"])
	if len(teams) == 0 {
		c.reply("🏟 No encontré el equipo «" + clampText(q, 50) + "».")
		return
	}
	team := jm(teams[0])
	lines := []string{"🏟 " + jtext(team["strTeam"]),
		"🏆 " + firstText(jtext(team["strLeague"]), "?") + "  •  📍 " + firstText(jtext(team["strLocation"]), "?"),
		"📅 " + firstText(jtext(team["intFormedYear"]), "?")}
	if text := strings.TrimSpace(jtext(team["strDescriptionEN"])); text != "" {
		lines = append(lines, "", clampText(text, 900))
	}
	lines = append(lines, "\n🔗 "+jtext(team["strWebsite"]))
	c.sendWithOptionalImage(strings.Join(lines, "\n"), jtext(team["strTeamBadge"]))
}

func (c *msgCtx) cmdCovid() {
	place := strings.TrimSpace(c.args)
	u := "https://disease.sh/v3/covid-19/all"
	if place != "" {
		u = "https://disease.sh/v3/covid-19/countries/" + url.PathEscape(place)
	}
	data, err := getMap(u)
	if err != nil {
		c.reply("🦠 No encontré datos de COVID-19 para «" + clampText(place, 50) + "».")
		return
	}
	name := firstText(jtext(data["country"]), "Mundo")
	c.reply(fmt.Sprintf("🦠 COVID-19 — %s\n\n• Casos: %.0f\n• Muertes: %.0f\n• Recuperados: %.0f\n• Activos: %.0f\n• Fallecidos por millón: %.1f",
		name, numf(data, "cases"), numf(data, "deaths"), numf(data, "recovered"), numf(data, "active"), numf(data, "deathsPerOneMillion")))
}

func (c *msgCtx) cmdApp() {
	q, ok := c.needArg("app")
	if !ok {
		return
	}
	data, err := getMap(buildURL("https://itunes.apple.com/search", map[string]string{"term": q, "entity": "software", "limit": "3"}))
	if err != nil {
		c.fail(err)
		return
	}
	apps := ja(data["results"])
	if len(apps) == 0 {
		c.reply("📱 No encontré apps de «" + clampText(q, 50) + "».")
		return
	}
	lines := []string{"📱 App Store: " + q, ""}
	for i, a := range apps {
		if i >= 3 {
			break
		}
		app := jm(a)
		lines = append(lines, "• "+jtext(app["trackName"]),
			"  👤 "+jtext(app["sellerName"])+"  •  ⭐ "+jtext(app["averageUserRating"])+"  •  💰 "+jtext(app["formattedPrice"]),
			"  "+jtext(app["trackViewUrl"]))
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

func (c *msgCtx) cmdUniversidad() {
	country, ok := c.needArg("universidad")
	if !ok {
		return
	}
	res, err := fetchJSONAny("http://universities.hipolabs.com/search?country="+url.QueryEscape(country), nil)
	if err != nil {
		c.fail(err)
		return
	}
	list := ja(res)
	if len(list) == 0 {
		c.reply("🎓 No encontré universidades de «" + clampText(country, 50) + "».")
		return
	}
	lines := []string{"🎓 Universidades de " + country + " (" + strconv.Itoa(len(list)) + "):", ""}
	for i, u := range list {
		if i >= 8 {
			break
		}
		item := jm(u)
		lines = append(lines, "• "+jtext(item["name"]))
		if domains := strList(item["domains"]); len(domains) > 0 {
			lines = append(lines, "  "+domains[0])
		}
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

func (c *msgCtx) cmdMar() {
	city, ok := c.needArg("mar")
	if !ok {
		return
	}
	lat, lon, place, err := geocodeCity(city)
	if err != nil {
		c.fail(err)
		return
	}
	u := fmt.Sprintf("https://marine-api.open-meteo.com/v1/marine?latitude=%.4f&longitude=%.4f&current=wave_height,wave_period,wave_direction,sea_surface_temperature&timezone=auto", lat, lon)
	data, err := getMap(u)
	if err != nil {
		c.fail(err)
		return
	}
	cur := jm(data["current"])
	if len(cur) == 0 {
		c.reply("🌊 No hay datos de oleaje para «" + clampText(city, 40) + "» (¿está lejos del mar?).")
		return
	}
	c.reply(fmt.Sprintf("🌊 %s\n\n• Altura de ola: %s m\n• Periodo: %s s\n• Dirección: %s°\n• Temperatura del mar: %s °C\n🕒 %s",
		place, jtext(cur["wave_height"]), jtext(cur["wave_period"]), jtext(cur["wave_direction"]), jtext(cur["sea_surface_temperature"]), jtext(cur["time"])))
}

func (c *msgCtx) cmdF1() {
	data, err := getMap("https://api.jolpi.ca/ergast/f1/current/last/results.json")
	if err != nil {
		c.fail(err)
		return
	}
	races := ja(jm(jm(data["MRData"])["RaceTable"])["Races"])
	if len(races) == 0 {
		c.reply("🏎 No hay resultados de F1 ahora mismo.")
		return
	}
	race := jm(races[0])
	lines := []string{"🏎 " + jtext(race["raceName"]) + " — " + jtext(race["date"]), ""}
	for i, r := range ja(race["Results"]) {
		if i >= 5 {
			break
		}
		result := jm(r)
		driver := jm(result["Driver"])
		lines = append(lines, fmt.Sprintf("%s. %s %s — %s", jtext(result["position"]), jtext(driver["givenName"]), jtext(driver["familyName"]), jtext(jm(result["Constructor"])["name"])))
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3000))
}

func (c *msgCtx) cmdHTTP() {
	code := strings.TrimSpace(c.args)
	n, err := strconv.Atoi(code)
	if err != nil || n < 100 || n > 599 {
		c.reply("Uso: " + c.app.findCommand("http").usage + "\nEjemplo: .http 404")
		return
	}
	meaning := map[int]string{200: "OK", 201: "Created", 204: "No Content", 301: "Moved Permanently", 302: "Found", 304: "Not Modified", 400: "Bad Request", 401: "Unauthorized", 403: "Forbidden", 404: "Not Found", 405: "Method Not Allowed", 408: "Request Timeout", 409: "Conflict", 418: "I'm a teapot", 429: "Too Many Requests", 500: "Internal Server Error", 502: "Bad Gateway", 503: "Service Unavailable", 504: "Gateway Timeout"}[n]
	caption := fmt.Sprintf("🐱 HTTP %d — %s", n, firstText(meaning, "código HTTP"))
	if err := c.sendImageURL(fmt.Sprintf("https://http.cat/%d.jpg", n), caption); err != nil {
		c.reply(caption)
	}
}

func (c *msgCtx) cmdDato() {
	data, err := getMap("https://uselessfacts.jsph.pl/api/v2/facts/random?language=es")
	if err != nil {
		if data, err = getMap("https://uselessfacts.jsph.pl/api/v2/facts/random"); err != nil {
			c.fail(err)
			return
		}
	}
	text := firstText(jtext(data["text"]), jtext(data["fact"]))
	if text == "" {
		c.reply("🧠 No encontré un dato curioso ahora mismo.")
		return
	}
	c.reply("🧠 " + clampText(text, 3000))
}

func (c *msgCtx) cmdPerro() {
	data, err := getMap("https://dog.ceo/api/breeds/image/random")
	if err != nil {
		c.fail(err)
		return
	}
	if err := c.sendImageURL(jtext(data["message"]), "🐶"); err != nil {
		c.fail(err)
	}
}

func (c *msgCtx) cmdGato() {
	u := fmt.Sprintf("https://cataas.com/cat?width=600&t=%d", rand.IntN(1e9))
	if err := c.sendImageURL(u, "🐱"); err != nil {
		c.fail(err)
	}
}

func (c *msgCtx) cmdZorro() {
	data, err := getMap("https://randomfox.ca/floof/")
	if err != nil {
		c.fail(err)
		return
	}
	if err := c.sendImageURL(jtext(data["image"]), "🦊"); err != nil {
		c.fail(err)
	}
}

func (c *msgCtx) cmdChiste() {
	data, err := getMap("https://v2.jokeapi.dev/joke/Any?lang=es&blacklistFlags=nsfw,racist,sexist")
	if err != nil || jb(data["error"]) {
		data, err = getMap("https://v2.jokeapi.dev/joke/Any?lang=en&blacklistFlags=nsfw,racist,sexist")
	}
	if err != nil || jb(data["error"]) {
		c.reply("😂 No encontré chistes ahora mismo.")
		return
	}
	if jtext(data["type"]) == "twopart" {
		c.reply("😂 " + jtext(data["setup"]) + "\n\n" + jtext(data["delivery"]))
		return
	}
	c.reply("😂 " + jtext(data["joke"]))
}

func jb(v any) bool {
	b, _ := v.(bool)
	return b
}

func (c *msgCtx) cmdConsejo() {
	data, err := getMap("https://api.adviceslip.com/advice")
	if err != nil {
		c.fail(err)
		return
	}
	c.reply("💡 " + firstText(jtext(jm(data["slip"])["advice"]), "No hay consejo ahora mismo."))
}

func (c *msgCtx) cmdAburrido() {
	data, err := getMap("https://bored-api.appbrewery.com/random")
	if err != nil {
		c.fail(err)
		return
	}
	c.reply(fmt.Sprintf("🎲 %s\n\n🏷 Tipo: %s  •  👥 Participantes: %s  •  💰 Precio: %s",
		jtext(data["activity"]), jtext(data["type"]), jtext(data["participants"]), jtext(data["price"])))
}

// ─────────────────────────── Comandos: grupos ───────────────────────────

func (c *msgCtx) cmdOn() {
	c.app.changeState(c.chat, func(s *groupState) { s.activo = true })
	c.reply("✅ Bot activado en este grupo.")
}

func (c *msgCtx) cmdOff() {
	c.app.changeState(c.chat, func(s *groupState) { s.activo = false })
	c.reply("🛑 Bot desactivado en este grupo.\nUn admin puede reactivarlo con *" + string(prefixes[0]) + "on*.")
}

func (c *msgCtx) cmdAntilink() {
	arg := strings.ToLower(strings.TrimSpace(c.args))
	switch arg {
	case "on", "activar":
		c.app.changeState(c.chat, func(s *groupState) { s.antilink = true })
		c.reply("🔗 Antilink activado: avisaré a quien mande enlaces (los admins no).")
	case "off", "desactivar":
		c.app.changeState(c.chat, func(s *groupState) { s.antilink = false })
		c.reply("🔗 Antilink desactivado.")
	case "kick", "expulsar":
		c.app.changeState(c.chat, func(s *groupState) { s.antilink = true; s.antilinkK = true })
		c.reply(fmt.Sprintf("🔨 Antilink activado en modo expulsión: quien mande un enlace será expulsado tras %d aviso(s).", warnMax))
	default:
		st := c.app.getState(c.chat)
		estado := "desactivado"
		if st.antilink {
			estado = "activado"
			if st.antilinkK {
				estado = fmt.Sprintf("activado (expulsa tras %d avisos)", warnMax)
			}
		}
		c.reply(fmt.Sprintf("🔗 Antilink: *%s*\n\nUso: %santilink on | off | kick", estado, string(prefixes[0])))
	}
}

func (c *msgCtx) cmdWelcome() {
	arg := strings.TrimSpace(c.args)
	lower := strings.ToLower(arg)

	switch {
	case lower == "on", lower == "activar":
		c.app.changeState(c.chat, func(s *groupState) { s.welcome = true })
		c.reply("👋 Bienvenida activada.")
	case lower == "off", lower == "desactivar":
		c.app.changeState(c.chat, func(s *groupState) { s.welcome = false })
		c.reply("👋 Bienvenida desactivada.")
	case strings.HasPrefix(lower, "texto "):
		texto := strings.TrimSpace(arg[len("texto "):])
		if texto == "" {
			c.reply("Escribe el mensaje después de *texto*.")
			return
		}
		c.app.changeState(c.chat, func(s *groupState) { s.welcomeText = texto; s.welcome = true })
		c.reply("✅ Mensaje de bienvenida guardado. Usa {nombre} y {grupo} como variables.")
	case arg == "":
		st := c.app.getState(c.chat)
		estado := "desactivada"
		if st.welcome {
			estado = "activada"
		}
		c.reply(fmt.Sprintf("👋 Bienvenida: *%s*\n\nMensaje actual:\n%s\n\nUso: %swelcome on | off | texto <mensaje>",
			estado, st.welcomeText, string(prefixes[0])))
	default:
		c.reply("Uso: " + c.app.findCommand("welcome").usage)
	}
}

func (c *msgCtx) cmdWarn() {
	target, ok := c.target()
	if !ok {
		c.reply("Uso: " + c.app.findCommand("warn").usage)
		return
	}
	total := c.app.warnAdd(c.chat, target.User)

	var motivoParts []string
	for _, f := range strings.Fields(c.args) {
		if !strings.HasPrefix(f, "@") {
			motivoParts = append(motivoParts, f)
		}
	}
	motivo := strings.Join(motivoParts, " ")

	line := fmt.Sprintf("⚠️ @%s tiene *%d/%d* avisos.", target.User, total, warnMax)
	if motivo != "" {
		line += "\n📝 Motivo: " + motivo
	}

	if total >= warnMax {
		if c.app.kickMember(c, target) {
			c.app.warnReset(c.chat, target.User)
			c.reply(fmt.Sprintf("🚪 @%s llegó a %d avisos y fue expulsado.", target.User, warnMax))
			return
		}
		line += fmt.Sprintf("\n❗ No pude expulsarlo (necesito ser administrador del grupo).")
	}
	c.reply(line)
}

func (c *msgCtx) cmdWarns() {
	list := c.app.warnList(c.chat)
	if len(list) == 0 {
		c.reply("✅ No hay advertencias en este grupo.")
		return
	}
	c.reply("⚠️ *Advertencias del grupo*\n\n" + strings.Join(list, "\n"))
}

func (c *msgCtx) cmdResetWarns() {
	target, ok := c.target()
	if !ok {
		c.reply("Uso: " + c.app.findCommand("resetwarns").usage)
		return
	}
	c.app.warnReset(c.chat, target.User)
	c.reply(fmt.Sprintf("✅ Avisos de @%s borrados.", target.User))
}

func (c *msgCtx) cmdKick() {
	target, ok := c.target()
	if !ok {
		c.reply("Uso: " + c.app.findCommand("kick").usage)
		return
	}
	if c.app.kickMember(c, target) {
		c.reply(fmt.Sprintf("🚪 @%s fue expulsado del grupo.", target.User))
	}
}

func (c *msgCtx) cmdMute() {
	target, ok := c.target()
	if !ok {
		c.reply("Uso: " + c.app.findCommand("mute").usage)
		return
	}
	c.app.setSilenced(c.chat, target.User, true)
	c.reply(fmt.Sprintf("🔇 El bot ignorará los comandos de @%s.", target.User))
}

func (c *msgCtx) cmdUnmute() {
	target, ok := c.target()
	if !ok {
		c.reply("Uso: " + c.app.findCommand("unmute").usage)
		return
	}
	c.app.setSilenced(c.chat, target.User, false)
	c.reply(fmt.Sprintf("🔊 El bot vuelve a atender a @%s.", target.User))
}

func (c *msgCtx) cmdTagall() {
	gi := c.groupInfo()
	if gi == nil {
		c.reply("❌ No pude leer los miembros del grupo.")
		return
	}

	var mentions []string
	var sb strings.Builder
	for i, p := range gi.Participants {
		if i >= 100 {
			break
		}
		mentions = append(mentions, p.JID.String())
		sb.WriteString("@" + p.JID.User + " ")
	}

	msg := strings.TrimSpace(c.args)
	if msg == "" {
		msg = "📢"
	}
	c.sendMention(strings.TrimSpace(sb.String())+"\n\n"+msg, mentions)
}

func (c *msgCtx) cmdHidetag() {
	gi := c.groupInfo()
	if gi == nil {
		c.reply("❌ No pude leer los miembros del grupo.")
		return
	}

	var mentions []string
	for i, p := range gi.Participants {
		if i >= 100 {
			break
		}
		mentions = append(mentions, p.JID.String())
	}

	msg := strings.TrimSpace(c.args)
	if msg == "" {
		msg = "📢"
	}
	c.sendMention(msg, mentions)
}

// ─────────────────────────── Comandos: notas ───────────────────────────

func (c *msgCtx) cmdSave() {
	args := strings.TrimSpace(c.args)
	sp := strings.IndexByte(args, ' ')
	if sp <= 0 || strings.TrimSpace(args[sp+1:]) == "" {
		c.reply("Uso: " + c.app.findCommand("save").usage)
		return
	}
	nombre := strings.ToLower(strings.TrimSpace(args[:sp]))
	texto := strings.TrimSpace(args[sp+1:])

	if err := c.app.noteSet(c.chat, nombre, texto); err != nil {
		c.reply("❌ No pude guardar la nota: " + err.Error())
		return
	}
	c.reply(fmt.Sprintf("📝 Nota *%s* guardada. Mírala con %snota %s", nombre, string(prefixes[0]), nombre))
}

func (c *msgCtx) cmdNota() {
	nombre := strings.ToLower(strings.TrimSpace(c.args))
	if nombre == "" {
		c.reply("Uso: " + c.app.findCommand("nota").usage)
		return
	}
	texto, ok := c.app.noteGet(c.chat, nombre)
	if !ok {
		c.reply("❓ No existe la nota *" + nombre + "*.")
		return
	}
	c.reply("📝 *" + nombre + "*\n\n" + texto)
}

func (c *msgCtx) cmdNotas() {
	list := c.app.noteList(c.chat)
	if len(list) == 0 {
		c.reply("📭 Este chat no tiene notas. Crea una con " + c.app.findCommand("save").usage)
		return
	}
	c.reply("📝 *Notas guardadas*\n\n• " + strings.Join(list, "\n• "))
}

func (c *msgCtx) cmdDelNota() {
	nombre := strings.ToLower(strings.TrimSpace(c.args))
	if nombre == "" {
		c.reply("Uso: " + c.app.findCommand("delnota").usage)
		return
	}
	if !c.app.noteDel(c.chat, nombre) {
		c.reply("❓ No existe la nota *" + nombre + "*.")
		return
	}
	c.reply("🗑️ Nota *" + nombre + "* borrada.")
}

// ─────────────────────────── Comandos: extras ───────────────────────────

func (c *msgCtx) cmdAfk() {
	if strings.EqualFold(strings.TrimSpace(c.args), "off") {
		c.app.afkDel(c.userKey)
		c.reply("✅ Ya no estás AFK.")
		return
	}
	motivo := strings.TrimSpace(c.args)
	if motivo == "" {
		motivo = "sin motivo"
	}
	c.app.afkSet(c.userKey, motivo)
	c.reply("😴 Quedaste AFK: " + motivo + "\nTe aviso cuando vuelvas a escribir.")
}

func (c *msgCtx) cmdSetReply() {
	args := strings.TrimSpace(c.args)
	idx := strings.Index(args, "=>")
	if idx <= 0 {
		c.reply("Uso: " + c.app.findCommand("setreply").usage + "\nEjemplo: .setreply hola => ¡Hola! 👋")
		return
	}
	trigger := strings.ToLower(strings.TrimSpace(args[:idx]))
	respuesta := strings.TrimSpace(args[idx+2:])
	if trigger == "" || respuesta == "" {
		c.reply("Falta el texto o la respuesta.")
		return
	}
	if err := c.app.autoReplySet(c.chat, trigger, respuesta); err != nil {
		c.reply("❌ No pude guardar la respuesta: " + err.Error())
		return
	}
	c.reply(fmt.Sprintf("✅ Cuando alguien escriba *%s* responderé automáticamente.", trigger))
}

func (c *msgCtx) cmdDelReply() {
	trigger := strings.ToLower(strings.TrimSpace(c.args))
	if trigger == "" {
		c.reply("Uso: " + c.app.findCommand("delreply").usage)
		return
	}
	if !c.app.autoReplyDel(c.chat, trigger) {
		c.reply("❓ No existe esa respuesta automática.")
		return
	}
	c.reply("🗑️ Respuesta automática borrada.")
}

func (c *msgCtx) cmdReplies() {
	keys := c.app.autoReplies(c.chat)
	if len(keys) == 0 {
		c.reply("📭 No hay respuestas automáticas en este chat.")
		return
	}
	sortStrings(keys)
	c.reply("💬 *Respuestas automáticas*\n\n• " + strings.Join(keys, "\n• "))
}

// ─────────────────────────── Envío y presencia ───────────────────────────

func (c *msgCtx) sendText(text string) {
	if !repliableChat(c.chat) {
		return
	}
	if _, err := sendText(c.client, c.chat, clampText(text, 6000)); err != nil {
		fmt.Printf("⚠️  No se pudo enviar respuesta a %s: %v\n", c.chat, err)
	}
}

func (c *msgCtx) sendMention(text string, mentions []string) {
	if !repliableChat(c.chat) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	msg := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String(clampText(text, 6000)),
		ContextInfo: &waE2E.ContextInfo{MentionedJID: mentions},
	}}
	if _, err := c.client.SendMessage(ctx, c.chat, msg); err != nil {
		fmt.Printf("⚠️  No se pudo enviar la mención a %s: %v\n", c.chat, err)
	}
}

func sendText(client *whatsmeow.Client, to types.JID, text string) (whatsmeow.SendResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return client.SendMessage(ctx, to, &waE2E.Message{Conversation: proto.String(text)})
}

// editText cambia el texto de un mensaje ya enviado (WhatsApp lo marca como
// editado) en lugar de mandar un segundo mensaje. Si la edición falla, manda el
// texto nuevo normal para no quedarse en "Midiendo latencia...".
func (c *msgCtx) editText(id types.MessageID, text string) {
	if !repliableChat(c.chat) || id == "" {
		c.reply(text)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	msg := c.client.BuildEdit(c.chat, id, &waE2E.Message{
		Conversation: proto.String(clampText(text, 6000)),
	})
	if _, err := c.client.SendMessage(ctx, c.chat, msg); err != nil && c.client.IsConnected() {
		c.reply(text)
	}
}

// progress manda el primer mensaje de un comando largo y guarda su ID para irlo
// editando después.
func (c *msgCtx) progress(text string) types.MessageID {
	if !repliableChat(c.chat) {
		return ""
	}
	resp, err := sendText(c.client, c.chat, clampText(text, 6000))
	if err != nil {
		return ""
	}
	return resp.ID
}

// say responde normalmente, pero si el comando ya abrió un mensaje de progreso
// (progressID), lo edita para no llenar el chat de mensajes sueltos.
func (c *msgCtx) say(text string) {
	if c.progressID != "" {
		c.editText(c.progressID, text)
		return
	}
	c.reply(text)
}

func presence(client *whatsmeow.Client, chat types.JID, state types.ChatPresence) {
	if !client.IsConnected() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = client.SendChatPresence(ctx, chat, state, types.ChatPresenceMediaText)
}

func (app *App) antilinkAction(c *msgCtx) {
	total := app.warnAdd(c.chat, c.userKey)
	st := app.getState(c.chat)

	if st.antilinkK && total >= warnMax && app.kickMember(c, c.sender) {
		app.warnReset(c.chat, c.userKey)
		c.reply(fmt.Sprintf("🚪 @%s mandó un enlace y fue expulsado (%d avisos).", c.sender.User, warnMax))
		return
	}
	c.reply(fmt.Sprintf("🔗 @%s los enlaces no están permitidos aquí.\n⚠️ Aviso *%d/%d*.", c.sender.User, total, warnMax))
}

func (app *App) kickMember(c *msgCtx, target types.JID) bool {
	gi := c.groupInfo()
	if gi != nil {
		if p := app.findParticipant(gi, target); p != nil {
			if p.IsAdmin || p.IsSuperAdmin {
				c.reply("⛔ No puedo expulsar a un administrador.")
				return false
			}
			if app.client.Store.ID != nil && sameUser(p.JID, app.client.Store.ID.ToNonAD()) {
				c.reply("⛔ No puedo expulsarme a mí mismo.")
				return false
			}
			target = p.JID
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := app.client.UpdateGroupParticipants(ctx, c.chat, []types.JID{target}, whatsmeow.ParticipantChangeRemove); err != nil {
		c.reply("❌ No pude expulsar: " + err.Error() + "\n¿Soy administrador del grupo?")
		return false
	}
	return true
}

// ─────────────────────────── AFK / antilink / permisos ───────────────────────────

func (app *App) afkCheck(c *msgCtx) {
	// Al escribir, el usuario deja de estar AFK.
	if _, _, ok := app.afkGet(c.userKey); ok {
		app.afkDel(c.userKey)
	}

	ci := contextInfo(c.evt.Message)
	if ci == nil {
		return
	}
	for _, raw := range ci.GetMentionedJID() {
		j, err := types.ParseJID(raw)
		if err != nil {
			continue
		}
		motivo, since, ok := app.afkGet(digitsOnly(j.User))
		if !ok {
			continue
		}
		extra := ""
		if motivo != "" && motivo != "sin motivo" {
			extra = " · " + motivo
		}
		c.reply(fmt.Sprintf("😴 @%s está AFK%s (hace %s).", j.User, extra, formatUptime(time.Since(since))))
		return
	}
}

func (app *App) isAdmin(c *msgCtx) bool {
	if isOwnerJID(c.sender) {
		return true
	}
	gi := c.groupInfo()
	if gi == nil {
		return false
	}
	p := app.findParticipant(gi, c.sender)
	return p != nil && (p.IsAdmin || p.IsSuperAdmin)
}

func (c *msgCtx) groupInfo() *types.GroupInfo {
	if c.grp == nil && c.chat.Server == types.GroupServer {
		c.grp, _ = c.app.groupInfo(c.chat, false)
	}
	return c.grp
}

func (app *App) groupInfo(jid types.JID, refresh bool) (*types.GroupInfo, error) {
	key := jid.String()
	app.infoMu.Lock()
	cached := app.infoCache[key]
	app.infoMu.Unlock()

	if cached != nil && !refresh && time.Since(cached.at) < 30*time.Second {
		return cached.info, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	gi, err := app.client.GetGroupInfo(ctx, jid)
	if err != nil {
		if cached != nil {
			return cached.info, nil
		}
		return nil, err
	}
	app.infoMu.Lock()
	app.infoCache[key] = &cachedGroupInfo{info: gi, at: time.Now()}
	app.infoMu.Unlock()
	return gi, nil
}

func (app *App) findParticipant(gi *types.GroupInfo, user types.JID) *types.GroupParticipant {
	if gi == nil {
		return nil
	}
	want := digitsOnly(user.User)
	for i := range gi.Participants {
		p := &gi.Participants[i]
		if digitsOnly(p.JID.User) == want ||
			digitsOnly(p.PhoneNumber.User) == want ||
			digitsOnly(p.LID.User) == want {
			return p
		}
	}
	return nil
}

func (c *msgCtx) target() (types.JID, bool) {
	ci := contextInfo(c.evt.Message)
	if ci != nil {
		if list := ci.GetMentionedJID(); len(list) > 0 {
			if j, err := types.ParseJID(list[0]); err == nil {
				return j.ToNonAD(), true
			}
		}
		if raw := ci.GetParticipant(); raw != "" {
			if j, err := types.ParseJID(raw); err == nil {
				return j.ToNonAD(), true
			}
		}
	}
	if d := digitsOnly(c.args); len(d) >= 8 {
		return types.NewJID(d, types.DefaultUserServer), true
	}
	return types.JID{}, false
}

// ─────────────────────────── Medios recibidos ───────────────────────────

type mediaCache struct {
	mu    sync.Mutex
	limit int
	items map[string]*waE2E.Message
	order []string
}

func newMediaCache(limit int) *mediaCache {
	return &mediaCache{limit: limit, items: make(map[string]*waE2E.Message)}
}

func (m *mediaCache) put(id string, msg *waE2E.Message) {
	if id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.items[id]; !ok {
		m.order = append(m.order, id)
	}
	m.items[id] = msg
	for len(m.order) > m.limit {
		old := m.order[0]
		m.order = m.order[1:]
		delete(m.items, old)
	}
}

func (m *mediaCache) get(id string) *waE2E.Message {
	if id == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.items[id]
}

// ─────────────────────────── Utilidades ───────────────────────────

func contextInfo(m *waE2E.Message) *waE2E.ContextInfo {
	if m == nil {
		return nil
	}
	if v := m.GetExtendedTextMessage(); v != nil {
		return v.GetContextInfo()
	}
	if v := m.GetImageMessage(); v != nil {
		return v.GetContextInfo()
	}
	if v := m.GetVideoMessage(); v != nil {
		return v.GetContextInfo()
	}
	if v := m.GetAudioMessage(); v != nil {
		return v.GetContextInfo()
	}
	if v := m.GetDocumentMessage(); v != nil {
		return v.GetContextInfo()
	}
	if v := m.GetStickerMessage(); v != nil {
		return v.GetContextInfo()
	}
	return nil
}

func mentionList(m *waE2E.Message) []string {
	if ci := contextInfo(m); ci != nil {
		return ci.GetMentionedJID()
	}
	return nil
}

func hasLink(text string) bool {
	t := strings.ToLower(text)
	for _, needle := range []string{"http://", "https://", "www.", "chat.whatsapp.com", "wa.me/", "t.me/"} {
		if strings.Contains(t, needle) {
			return true
		}
	}
	return false
}

func messageText(m *waE2E.Message) string {
	if m == nil {
		return ""
	}
	if t := m.GetConversation(); t != "" {
		return t
	}
	if t := m.GetExtendedTextMessage().GetText(); t != "" {
		return t
	}
	if c := m.GetImageMessage().GetCaption(); c != "" {
		return c
	}
	if c := m.GetVideoMessage().GetCaption(); c != "" {
		return c
	}
	if c := m.GetDocumentMessage().GetCaption(); c != "" {
		return c
	}
	return ""
}

// messageKindLabel nombra el tipo de mensaje para los logs de consola.
func messageKindLabel(m *waE2E.Message) string {
	switch {
	case m == nil:
		return "vacío"
	case m.GetReactionMessage() != nil:
		return "reacción"
	case m.GetImageMessage() != nil:
		return "imagen"
	case m.GetVideoMessage() != nil:
		return "video"
	case m.GetAudioMessage() != nil:
		return "audio"
	case m.GetStickerMessage() != nil:
		return "sticker"
	case m.GetDocumentMessage() != nil:
		return "documento"
	case m.GetLocationMessage() != nil:
		return "ubicación"
	case m.GetLiveLocationMessage() != nil:
		return "ubicación en vivo"
	case m.GetContactMessage() != nil:
		return "contacto"
	case m.GetContactsArrayMessage() != nil:
		return "contactos"
	case m.GetPollCreationMessage() != nil:
		return "encuesta"
	case m.GetEventMessage() != nil:
		return "evento"
	case m.GetButtonsMessage() != nil:
		return "botones"
	case m.GetListMessage() != nil:
		return "lista"
	case m.GetTemplateMessage() != nil:
		return "plantilla"
	case m.GetInteractiveMessage() != nil:
		return "interactivo"
	case m.GetProtocolMessage() != nil:
		return "sistema"
	case m.GetConversation() != "" || m.GetExtendedTextMessage() != nil:
		return "texto"
	}
	return "otro"
}

// oneLine deja el texto en una sola línea y lo recorta para el log.
func oneLine(s string, max int) string {
	s = strings.NewReplacer("\r", " ", "\n", " ⏎ ", "\t", " ").Replace(s)
	return clampText(strings.TrimSpace(s), max)
}

// logIncoming muestra en la consola cada mensaje recibido con su remitente,
// su chat, el tipo y el texto. Se silencia con LOG_MESSAGES=off.
func logIncoming(info types.MessageInfo, m *waE2E.Message) {
	from := info.Sender.ToNonAD().User
	if info.PushName != "" {
		from = info.PushName + " (" + from + ")"
	}
	chat := info.Chat.String()
	if info.Chat.Server == types.GroupServer {
		chat = "grupo " + chat
	}
	preview := messageText(m)
	if rx := m.GetReactionMessage(); rx != nil {
		preview = rx.GetText() + " → " + rx.GetKey().GetID()
	}
	if strings.TrimSpace(preview) == "" {
		preview = "—"
	}
	if hud.isActive() {
		hud.logMessage(string(info.ID), from, chat, messageKindLabel(m), oneLine(preview, 400))
		return
	}
	fmt.Printf("💬 %s · 👤 %s · %s · %s: %q\n",
		time.Now().Format("15:04:05"), from, chat, messageKindLabel(m), oneLine(preview, 150))
}

// logCommand muestra en la consola quién ejecutó qué comando y con qué args.
func logCommand(c *msgCtx) {
	from := c.sender.User
	if c.info.PushName != "" {
		from = c.info.PushName + " (" + from + ")"
	}
	args := c.args
	if args == "" {
		args = "—"
	}
	if hud.isActive() {
		hud.logCommand(string(c.info.ID), c.cmd, oneLine(args, 200))
		return
	}
	fmt.Printf("⌨️  %s · 👤 %s · %s · comando %q · args: %s\n",
		time.Now().Format("15:04:05"), from, c.chatKey, c.cmd, oneLine(args, 120))
}

func weatherName(code int) string {
	names := map[int]string{
		0: "despejado", 1: "mayormente despejado", 2: "parcialmente nublado", 3: "nublado",
		45: "niebla", 48: "niebla con escarcha",
		51: "llovizna ligera", 53: "llovizna moderada", 55: "llovizna intensa",
		56: "llovizna helada", 57: "llovizna helada intensa",
		61: "lluvia ligera", 63: "lluvia moderada", 65: "lluvia fuerte",
		66: "lluvia helada", 67: "lluvia helada fuerte",
		71: "nieve ligera", 73: "nieve moderada", 75: "nieve fuerte", 77: "granos de nieve",
		80: "chubascos ligeros", 81: "chubascos moderados", 82: "chubascos fuertes",
		85: "chubascos de nieve", 86: "chubascos de nieve fuertes",
		95: "tormenta", 96: "tormenta con granizo", 99: "tormenta fuerte con granizo",
	}
	if n, ok := names[code]; ok {
		return n
	}
	return "sin datos"
}

func httpGetJSON(u string, out any) error {
	body, err := httpGet(u)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

func httpGetText(u string, out *string) error {
	body, err := httpGet(u)
	if err != nil {
		return err
	}
	*out = string(body)
	return nil
}

func httpGet(u string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", botName+"/"+botVersion)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return body, nil
}

func restartSelf(bin string) error {
	cmd := exec.Command(bin, os.Args[1:]...)
	cmd.Env = append(os.Environ(), "BOTGO_RESTART_DELAY=1")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Start()
}

// Último dato bueno de la batería, para no dejar el ping sin línea cuando una
// lectura falla a medias.
var (
	batMu   sync.Mutex
	batLast string
	batWhen time.Time
)

// batteryLine lee el estado de la batería. Dentro de Termux devuelve siempre una
// línea: prueba la API de Termux (dos veces, por si la app Termux:API tarda en
// arrancar), después el sysfs de Android y, como último recurso, el último dato
// conocido. Fuera de Termux puede devolver "" y el ping sigue igual.
func batteryLine() string {
	if pct, carga, ok := batteryReading(); ok {
		line := fmt.Sprintf("• Batería: *%d%%* (%s)", pct, carga)
		batMu.Lock()
		batLast, batWhen = line, time.Now()
		batMu.Unlock()
		return line
	}

	batMu.Lock()
	last, when := batLast, batWhen
	batMu.Unlock()
	if last != "" {
		return fmt.Sprintf("%s · último dato, hace %s", last, formatUptime(time.Since(when)))
	}
	if inTermux() {
		return "• Batería: *sin dato* (revisa la app Termux:API)"
	}
	return ""
}

func batteryReading() (int, string, bool) {
	if pct, carga, ok := batteryFromTermuxAPI(); ok {
		return pct, carga, ok
	}
	return batteryFromSysfs()
}

// batteryFromTermuxAPI pregunta por la API de Termux (paquete termux-api).
func batteryFromTermuxAPI() (int, string, bool) {
	bin, err := exec.LookPath("termux-battery-status")
	if err != nil {
		// Se instala solo de fondo (paquete termux-api); el ping sigue igual.
		ensureTool("termux-battery-status")
		return 0, "", false
	}
	for _, wait := range []time.Duration{4 * time.Second, 5 * time.Second} {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		out, err := exec.CommandContext(ctx, bin).Output()
		cancel()
		if err != nil {
			continue
		}
		var st struct {
			Percentage int    `json:"percentage"`
			Plugged    string `json:"plugged"`
			Status     string `json:"status"`
		}
		if json.Unmarshal(out, &st) != nil {
			continue
		}
		return st.Percentage, chargeState(st.Plugged, st.Status), true
	}
	return 0, "", false
}

// batteryFromSysfs lee la batería directamente de Android: funciona aunque la
// app Termux:API no esté instalada.
func batteryFromSysfs() (int, string, bool) {
	dirs, err := filepath.Glob("/sys/class/power_supply/*")
	if err != nil {
		return 0, "", false
	}
	for _, dir := range dirs {
		if !strings.EqualFold(strings.TrimSpace(readSysFile(filepath.Join(dir, "type"))), "battery") {
			continue
		}
		pct, err := strconv.Atoi(strings.TrimSpace(readSysFile(filepath.Join(dir, "capacity"))))
		if err != nil || pct < 0 || pct > 100 {
			continue
		}
		carga := chargeState("", readSysFile(filepath.Join(dir, "status")))
		if carga == "descargando" && usbPowered(dirs) {
			carga = "conectada, sin cargar"
		}
		return pct, carga, true
	}
	return 0, "", false
}

// usbPowered dice si hay algún cargador conectado (online=1 en power_supply).
func usbPowered(dirs []string) bool {
	for _, dir := range dirs {
		if strings.EqualFold(strings.TrimSpace(readSysFile(filepath.Join(dir, "type"))), "battery") {
			continue
		}
		if strings.TrimSpace(readSysFile(filepath.Join(dir, "online"))) == "1" {
			return true
		}
	}
	return false
}

func readSysFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

// chargeState traduce al español cómo está la batería.
// ─────────────────────── Datos del dispositivo ───────────────────────

// propLineRe separa las líneas de `getprop`, del tipo [clave]: [valor].
var propLineRe = regexp.MustCompile(`^\[([^\]]+)\]: \[(.*)\]$`)

// cmdDispositivo muestra lo que el bot puede ver del teléfono donde corre:
// modelo, Android, procesador, RAM, almacenamiento y batería. Todo se lee de
// /proc, /sys y `getprop`, así que no hace falta root.
func (c *msgCtx) cmdDispositivo() {
	c.reply(deviceReport())
}

func deviceReport() string {
	props := androidProps()
	var sb strings.Builder
	sb.WriteString("📱 *Datos del dispositivo*\n\n")

	model := strings.TrimSpace(props["ro.product.model"])
	brand := strings.TrimSpace(props["ro.product.manufacturer"])
	switch {
	case model != "" && brand != "":
		fmt.Fprintf(&sb, "• Equipo: *%s* (%s)\n", model, brand)
	case model != "":
		fmt.Fprintf(&sb, "• Equipo: *%s*\n", model)
	default:
		if host, err := os.Hostname(); err == nil && host != "" {
			fmt.Fprintf(&sb, "• Equipo: *%s*\n", host)
		}
	}

	sistema := ""
	if rel := strings.TrimSpace(props["ro.build.version.release"]); rel != "" {
		sistema = "Android " + rel
		if sdk := strings.TrimSpace(props["ro.build.version.sdk"]); sdk != "" {
			sistema += " (API " + sdk + ")"
		}
		if patch := strings.TrimSpace(props["ro.build.version.security_patch"]); patch != "" {
			sistema += " · parche " + patch
		}
	} else {
		sistema = runtime.GOOS + "/" + runtime.GOARCH
	}
	if kernel := strings.TrimSpace(readSysFile("/proc/sys/kernel/osrelease")); kernel != "" {
		sistema += " · kernel " + kernel
	}
	fmt.Fprintf(&sb, "• Sistema: %s\n", sistema)

	cpu := firstText(strings.TrimSpace(props["ro.soc.model"]), strings.TrimSpace(props["ro.board.platform"]), cpuModelName())
	cpuLine := fmt.Sprintf("• Procesador: %d núcleos", runtime.NumCPU())
	if cpu != "" {
		cpuLine = "• Procesador: *" + cpu + "* · " + fmt.Sprintf("%d núcleos", runtime.NumCPU())
	}
	if mhz := cpuMaxMHz(); mhz > 0 {
		cpuLine += fmt.Sprintf(" · hasta %.2f GHz", mhz/1000)
	}
	if abi := firstText(strings.TrimSpace(props["ro.product.cpu.abi"]), runtime.GOARCH); abi != "" {
		cpuLine += " (" + abi + ")"
	}
	sb.WriteString(cpuLine + "\n")

	if used, total, ok := readMemInfo(); ok && total > 0 {
		fmt.Fprintf(&sb, "• RAM: *%s* libres de %s · usando %.0f%%\n",
			hudBytes(total-used), hudBytes(total), float64(used)/float64(total)*100)
	}

	dir := filepath.Dir(dbPath)
	if free, total, ok := diskSpace(dir); ok && total > 0 {
		fmt.Fprintf(&sb, "• Almacenamiento: *%s* libres de %s · usando %.0f%%\n",
			hudBytes(free), hudBytes(total), float64(total-free)/float64(total)*100)
	}
	if dir != "" && dir != "." {
		fmt.Fprintf(&sb, "• Carpeta del bot: %s\n", hudBytes(dirSize(dir)))
	}

	for _, line := range batteryDetailLines() {
		sb.WriteString(line + "\n")
	}

	if up, ok := systemUptime(); ok {
		fmt.Fprintf(&sb, "• Sistema encendido: %s\n", formatUptime(up))
	}
	fmt.Fprintf(&sb, "• Bot encendido: %s\n", formatUptime(time.Since(startTime)))
	if inTermux() {
		sb.WriteString("• Termux: sí")
	} else {
		sb.WriteString("• Termux: no")
	}
	return strings.TrimRight(sb.String(), "\n")
}

// androidProps lee todas las propiedades de Android con `getprop`. Fuera de
// Termux/Android devuelve un mapa vacío y el informe sigue con lo que sabe Go.
func androidProps() map[string]string {
	props := map[string]string{}
	bin, err := exec.LookPath("getprop")
	if err != nil {
		return props
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin).Output()
	if err != nil {
		return props
	}
	for _, line := range strings.Split(string(out), "\n") {
		if m := propLineRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			props[m[1]] = m[2]
		}
	}
	return props
}

// cpuModelName busca el nombre del procesador en /proc/cpuinfo.
func cpuModelName() string {
	for _, line := range strings.Split(readSysFile("/proc/cpuinfo"), "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "Hardware", "model name", "Processor", "cpu model":
			// Algunos kernels publican "unknown"; no sirve de nada mostrarlo.
			if v := strings.TrimSpace(val); v != "" && !strings.EqualFold(v, "unknown") && v != "0" {
				return v
			}
		}
	}
	return ""
}

// cpuMaxMHz devuelve la frecuencia máxima vista en cpufreq (en MHz). Los
// núcleos grandes suelen estar en los índices altos, así que se revisan todos.
func cpuMaxMHz() float64 {
	max := 0.0
	for i := 0; i < runtime.NumCPU(); i++ {
		p := fmt.Sprintf("/sys/devices/system/cpu/cpu%d/cpufreq/cpuinfo_max_freq", i)
		if v := parseNum(readSysFile(p)); v > max {
			max = v
		}
	}
	return max / 1000
}

// diskSpace devuelve el espacio libre y el total (en bytes) de la partición que
// contiene path. Usa `df -k`, que existe en Termux, Linux y macOS.
func diskSpace(path string) (free, total uint64, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "df", "-k", path).Output()
	if err != nil {
		// La carpeta puede no existir todavía (por ejemplo sessions/ antes del
		// primer arranque): se pregunta por la carpeta actual.
		out, err = exec.CommandContext(ctx, "df", "-k", ".").Output()
		if err != nil {
			return 0, 0, false
		}
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return 0, 0, false
	}
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 4 {
		return 0, 0, false
	}
	blocks := parseNum(fields[1])
	avail := parseNum(fields[3])
	if blocks <= 0 {
		return 0, 0, false
	}
	return uint64(avail * 1024), uint64(blocks * 1024), true
}

// dirSize suma el tamaño de los archivos de una carpeta.
func dirSize(path string) uint64 {
	var total uint64
	_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += uint64(info.Size())
		}
		return nil
	})
	return total
}

// systemUptime dice cuánto lleva encendido el teléfono (desde /proc/uptime).
func systemUptime() (time.Duration, bool) {
	fields := strings.Fields(readSysFile("/proc/uptime"))
	if len(fields) == 0 {
		return 0, false
	}
	secs, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || secs <= 0 {
		return 0, false
	}
	return time.Duration(secs * float64(time.Second)), true
}

// sysfsBattery devuelve el uevent de la batería sin el prefijo POWER_SUPPLY_.
func sysfsBattery() map[string]string {
	dirs, err := filepath.Glob("/sys/class/power_supply/*")
	if err != nil {
		return nil
	}
	for _, dir := range dirs {
		vals := map[string]string{}
		for _, line := range strings.Split(readSysFile(filepath.Join(dir, "uevent")), "\n") {
			key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
			if ok {
				vals[strings.TrimPrefix(key, "POWER_SUPPLY_")] = val
			}
		}
		if strings.EqualFold(strings.TrimSpace(vals["TYPE"]), "battery") {
			return vals
		}
	}
	return nil
}

// batteryDetailLines arma las líneas de batería del informe: porcentaje, estado
// de carga, capacidad de diseño y detalles (temperatura, voltaje, consumo).
func batteryDetailLines() []string {
	vals := sysfsBattery()
	if len(vals) == 0 {
		if pct, carga, ok := batteryReading(); ok {
			return []string{fmt.Sprintf("• Batería: *%d%%* (%s)", pct, carga)}
		}
		if inTermux() {
			return []string{"• Batería: sin dato (instala la app Termux:API)"}
		}
		return nil
	}
	pct, err := strconv.Atoi(strings.TrimSpace(vals["CAPACITY"]))
	if err != nil || pct < 0 || pct > 100 {
		return nil
	}
	line := fmt.Sprintf("• Batería: *%d%%* (%s)", pct, chargeState(vals["PLUGGED"], vals["STATUS"]))
	if mAh := batteryCapacityMAh(vals); mAh > 0 {
		line += fmt.Sprintf(" · %.0f mAh", mAh)
	}
	var details []string
	if t, ok := batteryTenths(vals["TEMP"]); ok {
		details = append(details, fmt.Sprintf("%.1f °C", t))
	}
	if v := parseNum(vals["VOLTAGE_NOW"]); v > 0 {
		details = append(details, fmt.Sprintf("%.2f V", v/1e6))
	}
	if cur := parseNum(vals["CURRENT_NOW"]); cur != 0 {
		details = append(details, fmt.Sprintf("%.0f mA", cur/1000))
	}
	if h := batteryHealth(vals["HEALTH"]); h != "" {
		details = append(details, "salud: "+h)
	}
	if tech := strings.TrimSpace(vals["TECHNOLOGY"]); tech != "" {
		details = append(details, tech)
	}
	out := []string{line}
	if len(details) > 0 {
		out = append(out, "  "+strings.Join(details, " · "))
	}
	return out
}

// batteryCapacityMAh calcula la capacidad de diseño. Android la publica en
// µAh (CHARGE_FULL_DESIGN) o, en algunos equipos, en µWh y µV.
func batteryCapacityMAh(vals map[string]string) float64 {
	if v := parseNum(vals["CHARGE_FULL_DESIGN"]); v > 0 {
		return v / 1000
	}
	if v := parseNum(vals["CHARGE_FULL"]); v > 0 {
		return v / 1000
	}
	if e, volt := parseNum(vals["ENERGY_FULL_DESIGN"]), parseNum(vals["VOLTAGE_MIN_DESIGN"]); e > 0 && volt > 0 {
		return e / volt * 1000
	}
	return 0
}

func batteryTenths(s string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	// Android publica la temperatura en décimas de grado: 315 = 31.5 °C.
	return v / 10, true
}

func batteryHealth(s string) string {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "GOOD":
		return "buena"
	case "OVERHEAT":
		return "caliente"
	case "COLD":
		return "fría"
	case "DEAD":
		return "agotada"
	case "OVER_VOLTAGE":
		return "voltaje alto"
	case "UNSPECIFIED_FAILURE", "FAILURE":
		return "con fallo"
	}
	return ""
}

func parseNum(s string) float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return v
}

func chargeState(plugged, status string) string {
	carga := "descargando"
	if p := strings.ToUpper(strings.TrimSpace(plugged)); p != "" && p != "UNPLUGGED" {
		carga = "cargando"
	}
	switch strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(status)), " ", "_") {
	case "CHARGING":
		carga = "cargando"
	case "FULL":
		carga = "cargando (llena)"
	case "NOT_CHARGING":
		carga = "conectada, sin cargar"
	case "DISCHARGING":
		carga = "descargando"
	}
	return carga
}

// ─────────────────────────── Registro (logs) ───────────────────────────

const (
	// Líneas que la consola guarda en memoria para el panel «registro».
	logRingSize = 60
	// Tope de una línea de registro.
	logLineMax = 500
)

type logEntry struct {
	at    time.Time
	level string
	scope string
	msg   string
}

// logHub es el registro central del bot: guarda las últimas líneas en memoria
// (el panel de la consola las pinta), las escribe en un archivo con fecha y
// hora, y las imprime en la consola cuando no hay animación.
type logHub struct {
	mu    sync.Mutex
	ring  []logEntry
	file  *os.File
	path  string
	plain bool
}

var logs = newLogHub()

func newLogHub() *logHub {
	h := &logHub{plain: !hud.enabled}
	path := strings.TrimSpace(envOr("LOG_FILE", filepath.Join(filepath.Dir(dbPath), "botgo.log")))
	switch strings.ToLower(path) {
	case "", "off", "no", "0", "false":
		return h
	}
	h.path = path
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return h
	}
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		h.file = f
	}
	return h
}

// write encola una línea de registro. DEBUG solo pasa si LOG_LEVEL=DEBUG.
func (l *logHub) write(level, scope, msg string) {
	level = strings.ToUpper(strings.TrimSpace(level))
	switch level {
	case "DEBUG":
		if !strings.EqualFold(logLevel, "DEBUG") {
			return
		}
	case "INFO", "WARN", "ERROR":
	default:
		level = "INFO"
	}
	msg = clampText(oneLine(strings.TrimSpace(msg), logLineMax), logLineMax)
	if msg == "" {
		return
	}
	e := logEntry{at: time.Now(), level: level, scope: strings.ToLower(clampText(scope, 10)), msg: msg}
	l.mu.Lock()
	l.ring = append(l.ring, e)
	if len(l.ring) > logRingSize {
		l.ring = l.ring[len(l.ring)-logRingSize:]
	}
	f, plain := l.file, l.plain
	l.mu.Unlock()
	if f != nil {
		fmt.Fprintf(f, "%s [%-5s] %-10s %s\n", e.at.Format("2006-01-02 15:04:05"), level, e.scope, msg)
	}
	if plain {
		fmt.Printf("%s [%-5s] %-10s %s\n", e.at.Format("15:04:05"), level, e.scope, msg)
	}
}

// recent devuelve las últimas n líneas, de la más vieja a la más nueva.
func (l *logHub) recent(n int) []logEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n <= 0 || len(l.ring) == 0 {
		return nil
	}
	if n > len(l.ring) {
		n = len(l.ring)
	}
	out := make([]logEntry, n)
	copy(out, l.ring[len(l.ring)-n:])
	return out
}

func (l *logHub) close() {
	l.mu.Lock()
	f := l.file
	l.file = nil
	l.mu.Unlock()
	if f != nil {
		f.Close()
	}
}

func logAt(level, scope, format string, a ...any) {
	logs.write(level, scope, fmt.Sprintf(format, a...))
}

func logInfo(scope, format string, a ...any) { logAt("INFO", scope, format, a...) }
func logWarn(scope, format string, a ...any) { logAt("WARN", scope, format, a...) }
func logErr(scope, format string, a ...any)  { logAt("ERROR", scope, format, a...) }

// ─────────────────────────── Red onion (Tor) ───────────────────────────

const (
	// Lo que puede tardar Tor en abrir el puerto tras arrancar.
	torBootWait = 90 * time.Second
	// Tope para instalar el paquete tor con pkg.
	torInstallCap = 15 * time.Minute
)

var (
	// Proxy SOCKS5 del Tor del bot. Es variable porque, si otro Tor ocupa el
	// 9050 (Orbot, por ejemplo), el bot arranca el suyo en otro puerto libre.
	torSocksMu   sync.RWMutex
	torSocksHost = "127.0.0.1:9050"
	torSocksURL  = "socks5://127.0.0.1:9050"
)

// torSocksAddr devuelve dónde escucha el SOCKS5 de Tor (127.0.0.1:puerto).
func torSocksAddr() string {
	torSocksMu.RLock()
	defer torSocksMu.RUnlock()
	return torSocksHost
}

// torProxyURL devuelve el SOCKS5 de Tor como URL de proxy.
func torProxyURL() string {
	torSocksMu.RLock()
	defer torSocksMu.RUnlock()
	return torSocksURL
}

// setTorSocks cambia el puerto SOCKS de Tor, con candado para que el panel y
// el bucle de pruebas lean siempre una dirección y una URL iguales.
func setTorSocks(addr string) {
	addr = strings.TrimSpace(addr)
	torSocksMu.Lock()
	torSocksHost = addr
	torSocksURL = "socks5://" + addr
	torSocksMu.Unlock()
}

var (
	torMu    sync.Mutex
	torProc  *exec.Cmd // el Tor que arrancó el bot (nil si se reutilizó uno abierto)
	torLog   *os.File
	torReady atomic.Bool

	// Estado que pinta el panel de Tor de la consola.
	torState = torStatus{state: "off"}
)

// torStatus es una foto del estado de Tor: si está apagado, arrancando, en
// línea o con error, cuánto lleva encendido y si WhatsApp sale por él.
type torStatus struct {
	state    string // off, starting, ready, failed
	detail   string
	pid      int
	external bool
	since    time.Time
	whatsapp bool
}

func torMark(state, detail string) {
	torMu.Lock()
	defer torMu.Unlock()
	torState.state, torState.detail = state, detail
	if state == "starting" {
		torState.since = time.Now()
	}
}

func torMarkReady(pid int, external bool) {
	torMu.Lock()
	defer torMu.Unlock()
	if torState.state != "ready" {
		torState.since = time.Now()
	}
	torState.state, torState.detail = "ready", ""
	torState.pid, torState.external = pid, external
}

func torSnapshot() torStatus {
	torMu.Lock()
	defer torMu.Unlock()
	return torState
}

// ── Tráfico que sale por Tor ──

// torHit es una consulta que salió (o intentó salir) por la red onion.
type torHit struct {
	at     time.Time
	method string
	host   string
	path   string
	query  string
	status int
	took   time.Duration
	size   int64
	err    string
	direct bool
}

// torMeter acumula el tráfico onion y lo escribe en sessions/tor/trafico.log.
type torMeter struct {
	mu     sync.Mutex
	hits   []torHit
	reqs   int
	fails  int
	direct int
	bytes  int64
	file   *os.File
}

type torMeterView struct {
	hits   []torHit
	reqs   int
	fails  int
	direct int
	bytes  int64
}

var onion = newTorMeter()

func newTorMeter() *torMeter {
	m := &torMeter{}
	dir := filepath.Join(filepath.Dir(dbPath), "tor")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return m
	}
	if f, err := os.OpenFile(filepath.Join(dir, "trafico.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		m.file = f
	}
	return m
}

// directHost dice si un destino va sin Tor. GitHub se queda directo porque
// bajar el binario de una actualización por onion tarda demasiado.
func directHost(host string) bool {
	h := strings.ToLower(host)
	return strings.HasSuffix(h, "github.com") || strings.HasSuffix(h, "githubusercontent.com")
}

// record guarda una consulta en memoria (panel de la consola) y en el archivo
// de tráfico de Tor, con hora, método, destino, resultado, duración y tamaño.
func (m *torMeter) record(h torHit) {
	if h.direct {
		m.mu.Lock()
		m.direct++
		m.mu.Unlock()
		return
	}
	m.mu.Lock()
	m.reqs++
	if h.size > 0 {
		m.bytes += h.size
	}
	if h.err != "" {
		m.fails++
	}
	m.hits = append(m.hits, h)
	if len(m.hits) > 12 {
		m.hits = m.hits[len(m.hits)-12:]
	}
	f := m.file
	m.mu.Unlock()
	if f == nil {
		return
	}
	result := fmt.Sprintf("%d", h.status)
	if h.err != "" {
		result = "ERROR " + h.err
	}
	size := "—"
	if h.size > 0 {
		size = hudBytes(uint64(h.size))
	}
	path := h.path
	if q := h.query; q != "" {
		path += "?" + q
	}
	fmt.Fprintf(f, "%s  [TOR]  %-6s %s%s  →  %s  ·  %d ms  ·  %s\n",
		h.at.Format("2006-01-02 15:04:05"), h.method, h.host, clampText(path, 120), result, h.took.Milliseconds(), size)
}

// snapshot devuelve el estado actual y las últimas n consultas (sin el archivo).
func (m *torMeter) snapshot(n int) torMeterView {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := torMeterView{reqs: m.reqs, fails: m.fails, direct: m.direct, bytes: m.bytes}
	if n > len(m.hits) {
		n = len(m.hits)
	}
	if n > 0 {
		v.hits = make([]torHit, n)
		copy(v.hits, m.hits[len(m.hits)-n:])
	}
	return v
}

// torTransport mide cada consulta HTTP y la anota en el log de Tor. El proxy
// real lo decide el Transport de abajo (GitHub directo, el resto por onion).
type torTransport struct{ base http.RoundTripper }

func (t *torTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h := torHit{
		at:     time.Now(),
		method: r.Method,
		host:   r.URL.Hostname(),
		path:   r.URL.Path,
		direct: directHost(r.URL.Hostname()),
	}
	if r.URL.RawQuery != "" {
		h.query = r.URL.RawQuery
	}
	resp, err := t.base.RoundTrip(r)
	h.took = time.Since(h.at)
	if err != nil {
		h.err = clampText(err.Error(), 160)
	} else if resp != nil {
		h.status = resp.StatusCode
		if resp.ContentLength > 0 {
			h.size = resp.ContentLength
		}
	}
	onion.record(h)
	return resp, err
}

// torWanted dice si el bot debe salir a Internet por Tor. En Termux va
// encendido por defecto; TOR=off lo apaga y TOR=on lo fuerza en cualquier sitio.
func torWanted() bool {
	switch strings.ToLower(strings.TrimSpace(envOr("TOR", "auto"))) {
	case "off", "no", "0", "false", "nunca", "never":
		return false
	case "on", "yes", "1", "true", "si", "sí":
		return true
	}
	return inTermux()
}

// portOpen dice si algo escucha ya en esa dirección local.
func portOpen(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func torPortOpen() bool { return portOpen(torSocksAddr()) }

// pickSocksPort busca el primer puerto SOCKS libre desde 9050. Solo el Tor que
// arranca el bot publica el panel como servicio onion: si Orbot u otro Tor ya
// tiene el 9050, el bot necesita un puerto propio.
func pickSocksPort() (string, bool) {
	for port := 9050; port <= 9059; port++ {
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		if !portOpen(addr) {
			return addr, true
		}
	}
	return "", false
}

// reuseExternalTor se queda con el Tor que ya está en el 9050 cuando el Tor
// propio no arranca (por ejemplo, porque otro proceso tiene la carpeta de
// datos cogida). Ese Tor no publica el panel, y se avisa.
func reuseExternalTor(logPath string) bool {
	if !portOpen("127.0.0.1:9050") {
		return false
	}
	setTorSocks("127.0.0.1:9050")
	if fi, err := os.Stat(logPath); err == nil {
		torLogStart.Store(fi.Size())
	}
	torMarkReady(0, true)
	logWarn("tor", "Reutilizo el Tor de 127.0.0.1:9050; ese Tor no publica el panel .onion")
	if host := readOnionHost(onionDirPath(), 0); host != "" {
		setOnionURL(host)
	}
	return true
}

// startTor deja Tor escuchando en 127.0.0.1:9050. Si ya hay uno abierto lo
// reutiliza; si falta el binario, instala el paquete con pkg (Termux).
func startTor() error {
	if err := startTorInner(); err != nil {
		torMark("failed", err.Error())
		return err
	}
	return nil
}

func startTorInner() error {
	addr, free := pickSocksPort()
	if !free {
		setTorSocks("127.0.0.1:9050")
		torMarkReady(0, true)
		logInfo("tor", "Ya hay un Tor abierto en %s; lo reutilizo", torSocksAddr())
		if host := readOnionHost(onionDirPath(), 0); host != "" {
			setOnionURL(host)
			logWarn("web", "Ese Tor es externo: el .onion http://%s solo abre si ese Tor publica el panel; el bot no puede publicarlo ahí", host)
		} else {
			logWarn("web", "Tor externo: el .onion solo se publica con el Tor que arranca el bot")
		}
		return nil
	}
	if addr != "127.0.0.1:9050" {
		logWarn("tor", "El 9050 ya lo usa otro Tor; arranco el mío en %s para poder publicar el panel", addr)
	}
	setTorSocks(addr)
	torMark("starting", "")
	logInfo("tor", "Arrancando Tor (%s)", torProxyURL())
	if _, err := exec.LookPath("tor"); err != nil {
		if err := installTorPackage(); err != nil {
			return err
		}
	}

	dir := torDirPath()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("no pude crear la carpeta de Tor: %v", err)
	}
	logPath := filepath.Join(dir, "tor.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("no pude abrir el registro de Tor: %v", err)
	}
	// Lo que escribió un Tor anterior no cuenta: un 100% viejo hacía creer que
	// el .onion ya abría cuando el Tor nuevo aún no había arrancado.
	if fi, err := logFile.Stat(); err == nil {
		torLogStart.Store(fi.Size())
	} else {
		torLogStart.Store(0)
	}

	// Además del SOCKS5, Tor publica el panel web como servicio onion.
	onionDir := onionDirPath()
	cmd := exec.Command("tor",
		"--SocksPort", addr,
		"--DataDirectory", dir,
		"--HiddenServiceDir", onionDir,
		"--HiddenServicePort", fmt.Sprintf("%d 127.0.0.1:%d", webOnionPort, activeWebPort()),
		"--Log", "notice stdout",
	)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return fmt.Errorf("no pude arrancar Tor: %v", err)
	}

	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()

	deadline := time.Now().Add(torBootWait)
	for {
		if portOpen(addr) {
			torMu.Lock()
			torProc, torLog = cmd, logFile
			torMu.Unlock()
			torMarkReady(cmd.Process.Pid, false)
			logInfo("tor", "Tor en línea · pid %d · %s", cmd.Process.Pid, torProxyURL())
			go publishOnion(onionDir)
			return nil
		}
		select {
		case <-exited:
			logFile.Close()
			if reuseExternalTor(logPath) {
				return nil
			}
			return fmt.Errorf("Tor se cerró al arrancar; revisa %s", logPath)
		default:
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			logFile.Close()
			if reuseExternalTor(logPath) {
				return nil
			}
			return fmt.Errorf("Tor no abrió el puerto %s a tiempo", addr)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// installTorPackage instala Tor con pkg. Solo funciona en Termux.
func installTorPackage() error {
	bin := pkgBin()
	if bin == "" {
		return errors.New("tor no está instalado y no hay pkg para instalarlo")
	}
	logInfo("tor", "Instalando el paquete tor (la primera vez tarda un poco)")
	ctx, cancel := context.WithTimeout(context.Background(), torInstallCap)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "install", "-y", "tor")
	cmd.Env = append(os.Environ(),
		"DEBIAN_FRONTEND=noninteractive",
		"DEBCONF_NONINTERACTIVE_SEEN=true",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("no pude instalar tor: %v · %s", err, clampText(strings.TrimSpace(string(out)), 300))
	}
	if _, err := exec.LookPath("tor"); err != nil {
		return errors.New("el paquete tor se instaló, pero el comando tor no aparece en PATH")
	}
	return nil
}

// useTor manda el tráfico del bot por el SOCKS5 de Tor: WhatsApp (websocket,
// mensajes y medios) y las descargas. GitHub se queda directo, porque bajar el
// binario de una actualización por la red onion tarda demasiado.
func useTor(client *whatsmeow.Client) error {
	// WhatsApp se queda directo: la conexión con sus servidores va sin Tor.
	// Solo las descargas y las consultas HTTP del bot salen por la red onion.
	proxyURL, err := url.Parse(torProxyURL())
	if err != nil {
		return err
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		if tt, isTor := http.DefaultTransport.(*torTransport); isTor {
			base, ok = tt.base.(*http.Transport)
		}
	}
	if !ok {
		return errors.New("no pude preparar el transporte HTTP para Tor")
	}
	tr := base.Clone()
	tr.Proxy = func(r *http.Request) (*url.URL, error) {
		if directHost(r.URL.Hostname()) {
			return nil, nil
		}
		return proxyURL, nil
	}
	http.DefaultTransport = &torTransport{base: tr}
	torReady.Store(true)
	torMu.Lock()
	torState.whatsapp = false
	torMu.Unlock()
	logInfo("tor", "Descargas y consultas salen por %s · WhatsApp y GitHub quedan directos", torProxyURL())
	return nil
}

// stopTor apaga el Tor que arrancó el bot. No toca uno que ya estaba abierto.
func stopTor() {
	torMu.Lock()
	cmd := torProc
	torProc = nil
	torMu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		logInfo("tor", "Tor detenido (pid %d)", cmd.Process.Pid)
	}
	torMark("off", "")
}

// ─────────────────────── Panel web (página en vivo) ───────────────────────

const (
	// Puerto local del panel. Tor lo publica como servicio onion.
	webDefaultPort = 8099
	// Puerto interno que usa Tor para el servicio onion.
	webOnionPort = 80
)

// onionCheckEvery es el tiempo entre pruebas automáticas de la página onion.
const onionCheckEvery = time.Minute

var (
	webSrv         *http.Server
	webURLMu       sync.Mutex
	onionHost      string
	onionCheck     onionCheckResult
	onionWatchOnce sync.Once
	// webListenPort es el puerto donde de verdad escucha el panel. Si el
	// preferido está ocupado, se busca otro y Tor publica ese mismo.
	webListenPort atomic.Int64
	webListenErr  atomic.Value
)

// webPort es el puerto preferido del panel (WEB_PORT o 8099).
func webPort() int {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("WEB_PORT"))); err == nil && n > 0 && n < 65536 {
		return n
	}
	return webDefaultPort
}

// activeWebPort es el puerto real del panel: el que quedó libre al arrancar.
func activeWebPort() int {
	if p := webListenPort.Load(); p > 0 {
		return int(p)
	}
	return webPort()
}

func webLocalURL() string { return fmt.Sprintf("http://127.0.0.1:%d", activeWebPort()) }

// listenPanel abre el panel en 127.0.0.1. Si el puerto preferido está ocupado
// (por ejemplo, por un bot viejo que no se cerró), prueba los siguientes hasta
// encontrar uno libre: así el panel y el servicio onion usan el mismo puerto.
func listenPanel() (net.Listener, error) {
	var lastErr error
	for i := 0; i <= 10; i++ {
		port := webPort() + i
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			webListenPort.Store(int64(port))
			return ln, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func onionURL() string {
	webURLMu.Lock()
	defer webURLMu.Unlock()
	if onionHost == "" {
		return ""
	}
	return "http://" + onionHost
}

func setOnionURL(host string) {
	webURLMu.Lock()
	onionHost = strings.TrimSpace(host)
	webURLMu.Unlock()
}

// readOnionHost espera a que Tor escriba el hostname del servicio onion.
func readOnionHost(dir string, wait time.Duration) string {
	path := filepath.Join(dir, "hostname")
	deadline := time.Now().Add(wait)
	for {
		if b, err := os.ReadFile(path); err == nil {
			if host := strings.TrimSpace(string(b)); strings.HasSuffix(host, ".onion") {
				return host
			}
		}
		if time.Now().After(deadline) {
			return ""
		}
		time.Sleep(time.Second)
	}
}

// torDirPath es la carpeta de Tor del bot, en ruta absoluta. Tor resuelve las
// rutas relativas desde su propio directorio de trabajo, así que una ruta
// relativa puede acabar en otro sitio.
func torDirPath() string {
	dir := filepath.Join(filepath.Dir(dbPath), "tor")
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

// onionDirPath es la carpeta del servicio onion: guarda hostname y las claves.
func onionDirPath() string { return filepath.Join(torDirPath(), "onion") }

// onionLogPath es el registro que escribe el Tor del bot.
func onionLogPath() string { return filepath.Join(torDirPath(), "tor.log") }

// torLogStart marca desde qué byte se lee el registro del Tor actual. Lo que
// escribió un Tor anterior no cuenta: un 100% viejo daba un .onion falso.
var torLogStart atomic.Int64

// torLogText devuelve el registro de Tor desde el byte `from` (0 = entero).
func torLogText(path string, from int64) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if from > 0 && int64(len(b)) > from {
		b = b[from:]
	}
	return string(b)
}

// torLogLastLines devuelve las últimas n líneas del registro de Tor actual.
func torLogLastLines(n int) []string {
	text := torLogText(onionLogPath(), torLogStart.Load())
	if text == "" {
		return nil
	}
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

var torBootstrapRe = regexp.MustCompile(`Bootstrapped (\d+)%`)

// torBootstrap lee el registro de Tor y devuelve el último porcentaje de
// arranque y el último aviso o error. Un .onion con menos del 100% no abre.
func torBootstrap(logPath string) (int, string) {
	text := torLogText(logPath, torLogStart.Load())
	if text == "" {
		return 0, ""
	}
	lineas := strings.Split(text, "\n")
	pct, last := 0, ""
	for i := len(lineas) - 1; i >= 0 && i >= len(lineas)-400; i-- {
		l := strings.TrimSpace(lineas[i])
		if l == "" {
			continue
		}
		if last == "" && (strings.Contains(l, "[warn]") || strings.Contains(l, "[err]")) {
			last = l
		}
		if m := torBootstrapRe.FindStringSubmatch(l); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n > pct {
				pct = n
			}
		}
	}
	return pct, last
}

// onionCheckResult es lo que dio la última prueba de la página onion.
type onionCheckResult struct {
	OK  bool
	MS  int64
	Msg string
	At  time.Time
}

// setOnionCheck guarda el resultado de la última prueba de la página onion.
func setOnionCheck(res onionCheckResult) {
	webURLMu.Lock()
	onionCheck = res
	webURLMu.Unlock()
}

func onionCheckState() onionCheckResult {
	webURLMu.Lock()
	defer webURLMu.Unlock()
	return onionCheck
}

// torHiddenServiceLines devuelve las últimas líneas del registro del Tor actual
// que hablan del servicio onion: dicen si lo publicó o si dio un error.
func torHiddenServiceLines(n int) []string {
	text := torLogText(onionLogPath(), torLogStart.Load())
	if text == "" {
		return nil
	}
	var out []string
	for _, l := range strings.Split(text, "\n") {
		low := strings.ToLower(l)
		if !strings.Contains(low, "hidden service") && !strings.Contains(low, "hidden_service") && !strings.Contains(low, "onion service") {
			continue
		}
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, clampText(l, 140))
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// onionDiagLines revisa cada pieza que hace falta para que el .onion abra y
// devuelve una lista corta. Así la tarjeta del panel dice cuál falla: el Tor,
// el puerto del panel, el SOCKS, el hostname o el arranque de Tor.
func onionDiagLines() []string {
	var out []string
	ts := torSnapshot()
	owner := "Tor del bot"
	if ts.external {
		owner = "Tor externo (no publica el panel)"
	}
	out = append(out, fmt.Sprintf("%s · %s · %s", owner, ts.state, torSocksAddr()))

	panelHost := strings.TrimPrefix(webLocalURL(), "http://")
	if v := webListenErr.Load(); v != nil {
		if msg, ok := v.(string); ok && msg != "" {
			out = append(out, "Panel local con error: "+clampText(msg, 120))
		} else {
			out = append(out, "Panel local escuchando en "+webLocalURL())
		}
	} else if portOpen(panelHost) {
		out = append(out, "Panel local escuchando en "+webLocalURL())
	} else {
		out = append(out, "El panel NO escucha en "+webLocalURL())
	}
	if !portOpen(torSocksAddr()) {
		out = append(out, "El SOCKS de Tor está cerrado en "+torSocksAddr()+" (Tor no arrancó)")
	}
	hp := filepath.Join(onionDirPath(), "hostname")
	if _, err := os.ReadFile(hp); err != nil {
		out = append(out, "Tor no dejó "+hp+": el servicio onion no existe")
	}
	if pct, last := torBootstrap(onionLogPath()); pct > 0 && pct < 100 {
		out = append(out, fmt.Sprintf("Tor va por el %d%%; el .onion abre al 100%% · %s", pct, clampText(last, 90)))
	}
	out = append(out, torHiddenServiceLines(2)...)
	return out
}

// onionCheckBusy evita que dos pruebas de la página onion se solapen (la del
// arranque y la del bucle de cada minuto), porque ambas usan el mismo Tor y
// podrían dejar resultados contradictorios.
var onionCheckBusy atomic.Bool

// checkOnionPage abre la página onion a través del propio Tor del bot, igual
// que un navegador, y cuenta si responde y cuánto tarda. Así el bot comprueba
// solo que el .onion de verdad existe y sirve la página. Reintenta una vez si
// la primera prueba falla, porque la red onion puede tardar en establecer el
// circuito de regreso a la propia página.
func checkOnionPage(host string, wait time.Duration) onionCheckResult {
	host = strings.TrimPrefix(strings.TrimSpace(host), "http://")
	if host == "" {
		return onionCheckResult{At: time.Now(), Msg: "todavía no hay dirección onion que probar"}
	}
	// Si ya hay una prueba en curso, devolvemos el último resultado guardado
	// en vez de lanzar otra que solaparía y podría sobrescribir.
	if !onionCheckBusy.CompareAndSwap(false, true) {
		return onionCheckState()
	}
	defer onionCheckBusy.Store(false)

	// No tiene sentido probar el .onion si Tor todavía no terminó de arrancar:
	// la prueba solo daría un timeout confuso. Se informa el estado real.
	if torWanted() {
		if pct, _ := torBootstrap(onionLogPath()); pct < 100 {
			return onionCheckResult{At: time.Now(), Msg: fmt.Sprintf("Tor aún no está al 100%% (%d%%); el .onion abre al llegar al 100%%.", pct)}
		}
	}

	proxyURL, err := url.Parse(torProxyURL())
	if err != nil {
		return onionCheckResult{At: time.Now(), Msg: "no pude leer el proxy de Tor: " + err.Error()}
	}

	var last onionCheckResult
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			time.Sleep(10 * time.Second)
		}
		res := onionCheckResult{At: time.Now()}
		tr := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
		client := &http.Client{Transport: tr, Timeout: wait}
		start := time.Now()
		resp, err := client.Get("http://" + host + "/healthz")
		tr.CloseIdleConnections()
		if err != nil {
			res.MS = time.Since(start).Milliseconds()
			res.Msg = "la página no responde: " + clampText(err.Error(), 200)
		} else {
			defer resp.Body.Close()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 120))
			res.MS = time.Since(start).Milliseconds()
			res.At = time.Now()
			if resp.StatusCode != http.StatusOK {
				res.Msg = fmt.Sprintf("la página responde %d en %d ms: %s", resp.StatusCode, res.MS, clampText(strings.TrimSpace(string(body)), 120))
			} else {
				res.OK = true
				res.Msg = fmt.Sprintf("la página responde 200 (%q) en %d ms", strings.TrimSpace(string(body)), res.MS)
			}
		}
		last = res
		if res.OK {
			break
		}
	}
	setOnionCheck(last)
	return last
}

// startOnionWatch prueba la página onion cada minuto desde el propio bot y por
// su Tor. Guarda el resultado para la tarjeta del panel y para el comando, así
// no hace falta mandar .onion para saber si la página responde.
func startOnionWatch() {
	onionWatchOnce.Do(func() {
		go func() {
			lastOK, logged := false, false
			for {
				host := strings.TrimPrefix(onionURL(), "http://")
				if host == "" {
					time.Sleep(10 * time.Second)
					continue
				}
				res := checkOnionPage(host, 40*time.Second)
				setOnionCheck(res)
				// Solo se escribe en el registro cuando el resultado cambia, para
				// no llenar la consola con una línea por minuto.
				if !logged || res.OK != lastOK {
					if res.OK {
						logInfo("web", "Prueba automática de la página onion: %s", res.Msg)
					} else {
						logWarn("web", "Prueba automática de la página onion: %s", res.Msg)
					}
					lastOK, logged = res.OK, true
				}
				time.Sleep(onionCheckEvery)
			}
		}()
	})
}

// publishOnion lee la dirección que publicó Tor y la deja lista para el comando.
// El archivo hostname aparece al arrancar, pero el .onion solo abre cuando Tor
// termina de arrancar, así que se avisa "en línea" al llegar al 100%.
func publishOnion(dir string) {
	host := readOnionHost(dir, 90*time.Second)
	if host == "" {
		logWarn("web", "Tor no publicó el .onion; el panel sigue solo en %s", webLocalURL())
		return
	}
	setOnionURL(host)
	logPath := onionLogPath()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		pct, last := torBootstrap(logPath)
		if pct >= 100 {
			logInfo("web", "Página onion en línea: http://%s", host)
			res := checkOnionPage(host, 90*time.Second)
			setOnionCheck(res)
			if res.OK {
				logInfo("web", "Prueba de la página onion: %s", res.Msg)
			} else {
				logWarn("web", "Prueba de la página onion: %s", res.Msg)
			}
			return
		}
		if time.Now().After(deadline) {
			logWarn("web", "El .onion http://%s todavía no abre: Tor va por el %d%% · %s · revisa %s",
				host, pct, clampText(last, 160), logPath)
			return
		}
		time.Sleep(2 * time.Second)
	}
}

// startStatusServer abre el panel web en localhost. Funciona con o sin Tor;
// con Tor además queda publicado como servicio onion.
func startStatusServer() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", handleStatusPage)
	mux.HandleFunc("/api/state", handleStatusState)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})
	ln, err := listenPanel()
	if err != nil {
		webListenErr.Store(err.Error())
		logErr("web", "No pude abrir el panel en %s: %v", webLocalURL(), err)
		startOnionWatch()
		return
	}
	if p := activeWebPort(); p != webPort() {
		logWarn("web", "El puerto %d está ocupado; el panel usa el %d y Tor publica ese", webPort(), p)
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	webSrv = srv
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			webListenErr.Store(err.Error())
			logErr("web", "El panel se cerró en %s: %v", webLocalURL(), err)
		}
	}()
	logInfo("web", "Panel en vivo en %s", webLocalURL())
	startOnionWatch()
}

func stopStatusServer() {
	if webSrv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = webSrv.Shutdown(ctx)
}

// hudState es la foto de rendimiento y actividad que usa el panel web.
type hudState struct {
	connected, offline, updating bool
	started                      time.Time
	msgs, cmds, queued           int
	cpu, mem, load               float64
	memUsed, memTotal, heap      uint64
	goroutines                   int
	downloads                    []hudDownload
}

// state toma una foto de la consola (también sin animación) para la página web.
func (h *consoleHUD) state() hudState {
	if h == nil {
		return hudState{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.samplePerfLocked(time.Now())
	st := hudState{
		connected:  h.connected,
		offline:    h.offline,
		updating:   h.updating,
		started:    h.start,
		msgs:       h.msgs,
		cmds:       h.cmds,
		queued:     len(h.queue),
		cpu:        h.cpuPct,
		mem:        h.memPct,
		load:       h.loadAvg,
		memUsed:    h.memUsed,
		memTotal:   h.memTotal,
		heap:       h.heapBytes,
		goroutines: h.goroutines,
	}
	st.downloads = make([]hudDownload, len(h.dls))
	for i, d := range h.dls {
		st.downloads[i] = *d
	}
	return st
}

type webLog struct {
	At    string `json:"at"`
	Level string `json:"level"`
	Scope string `json:"scope"`
	Msg   string `json:"msg"`
}

type webHit struct {
	At     string `json:"at"`
	Method string `json:"method"`
	Host   string `json:"host"`
	Path   string `json:"path"`
	Status int    `json:"status"`
	MS     int64  `json:"ms"`
	Size   int64  `json:"size"`
	Err    string `json:"err,omitempty"`
}

type webDownload struct {
	Label  string `json:"label"`
	Pct    int    `json:"pct"`
	Done   int64  `json:"done"`
	Total  int64  `json:"total"`
	OK     bool   `json:"ok"`
	Failed bool   `json:"failed"`
}

type webState struct {
	Version    string        `json:"version"`
	Uptime     int64         `json:"uptime"`
	Started    string        `json:"started"`
	WhatsApp   string        `json:"whatsapp"`
	Messages   int           `json:"messages"`
	Commands   int           `json:"commands"`
	Queue      int           `json:"queue"`
	CPU        float64       `json:"cpu"`
	Mem        float64       `json:"mem"`
	MemUsed    uint64        `json:"mem_used"`
	MemTotal   uint64        `json:"mem_total"`
	Heap       uint64        `json:"heap"`
	Goroutines int           `json:"goroutines"`
	Load       float64       `json:"load"`
	Cores      int           `json:"cores"`
	TorState   string        `json:"tor_state"`
	TorDetail  string        `json:"tor_detail"`
	Socks      string        `json:"socks"`
	TorPID     int           `json:"tor_pid"`
	TorUptime  int64         `json:"tor_uptime"`
	Req        int           `json:"req"`
	Fails      int           `json:"fails"`
	Bytes      int64         `json:"bytes"`
	Direct     int           `json:"direct"`
	Hits       []webHit      `json:"hits"`
	Logs       []webLog      `json:"logs"`
	Downloads  []webDownload `json:"downloads"`
	Onion      string        `json:"onion"`
	OnionOK    bool          `json:"onion_ok"`
	OnionMS    int64         `json:"onion_ms"`
	OnionMsg   string        `json:"onion_msg"`
	OnionAge   int64         `json:"onion_age"`
	OnionDiag  []string      `json:"onion_diag"`
	Local      string        `json:"local"`
}

func buildWebState() webState {
	st := hud.state()
	ts := torSnapshot()
	mv := onion.snapshot(8)

	wa := "connecting"
	switch {
	case st.offline:
		wa = "offline"
	case st.connected:
		wa = "online"
	}

	s := webState{
		Version:    botVersion,
		Uptime:     int64(time.Since(startTime).Seconds()),
		Started:    startTime.Format("02/01/2006 15:04:05"),
		WhatsApp:   wa,
		Messages:   st.msgs,
		Commands:   st.cmds,
		Queue:      st.queued,
		CPU:        st.cpu,
		Mem:        st.mem,
		MemUsed:    st.memUsed,
		MemTotal:   st.memTotal,
		Heap:       st.heap,
		Goroutines: st.goroutines,
		Load:       st.load,
		Cores:      runtime.NumCPU(),
		TorState:   ts.state,
		TorDetail:  ts.detail,
		Socks:      torProxyURL(),
		TorPID:     ts.pid,
		Req:        mv.reqs,
		Fails:      mv.fails,
		Bytes:      mv.bytes,
		Direct:     mv.direct,
		Onion:      onionURL(),
		Local:      webLocalURL(),
	}
	if ts.state == "ready" && !ts.since.IsZero() {
		s.TorUptime = int64(time.Since(ts.since).Seconds())
	}
	chk := onionCheckState()
	s.OnionOK, s.OnionMS, s.OnionMsg = chk.OK, chk.MS, chk.Msg
	s.OnionDiag = onionDiagLines()
	s.OnionAge = -1
	if !chk.At.IsZero() {
		s.OnionAge = int64(time.Since(chk.At).Seconds())
	}
	for _, h := range mv.hits {
		s.Hits = append(s.Hits, webHit{
			At: h.at.Format("15:04:05"), Method: h.method, Host: h.host,
			Path: clampText(h.path, 60), Status: h.status,
			MS: h.took.Milliseconds(), Size: h.size, Err: h.err,
		})
	}
	for _, e := range logs.recent(20) {
		s.Logs = append(s.Logs, webLog{At: e.at.Format("15:04:05"), Level: e.level, Scope: e.scope, Msg: e.msg})
	}
	for _, d := range st.downloads {
		s.Downloads = append(s.Downloads, webDownload{
			Label: d.label, Pct: d.pct, Done: d.done, Total: d.total, OK: d.ok, Failed: d.failed,
		})
	}
	return s
}

func handleStatusState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(buildWebState())
}

// statusPageHTML es la página del panel. Se refresca sola con /api/state, así
// que muestra el rendimiento y el registro del bot en tiempo real.
const statusPageHTML = `<!doctype html>
<html lang="es">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>GuraBot · panel en vivo</title>
<style>
:root{--bg:#08151f;--card:#0f2233;--line:#1b3a52;--cyan:#5ee7ff;--pink:#ff9ad5;--txt:#e6f7ff;--dim:#8fb3c9;--ok:#4ade80;--warn:#fbbf24;--bad:#f87171}
*{box-sizing:border-box}
body{margin:0;padding:16px;background:radial-gradient(circle at 20% 0%,#10314a,var(--bg) 60%);color:var(--txt);font:14px/1.5 system-ui,-apple-system,Segoe UI,Roboto,sans-serif;min-height:100vh}
h1{font-size:18px;margin:0 0 4px;display:flex;gap:8px;align-items:center;flex-wrap:wrap}
.sub{color:var(--dim);font-size:12px;margin-bottom:14px}
.chips{display:flex;flex-wrap:wrap;gap:8px;margin-bottom:14px}
.chip{background:var(--card);border:1px solid var(--line);border-radius:999px;padding:5px 11px;font-size:12px;color:var(--dim)}
.chip b{color:var(--txt);font-weight:600}
.grid{display:grid;gap:12px;grid-template-columns:repeat(auto-fit,minmax(260px,1fr))}
.card{background:var(--card);border:1px solid var(--line);border-radius:14px;padding:14px}
.card h2{font-size:11px;text-transform:uppercase;letter-spacing:.08em;color:var(--cyan);margin:0 0 10px}
.row{display:flex;justify-content:space-between;gap:10px;padding:3px 0;font-size:13px}
.row span:first-child{color:var(--dim)}
.bar{height:8px;border-radius:99px;background:#122c40;overflow:hidden;margin:8px 0 2px}
.bar i{display:block;height:100%;background:linear-gradient(90deg,var(--cyan),var(--pink));transition:width .4s}
table{width:100%;border-collapse:collapse;font-size:12px}
th,td{text-align:left;padding:5px 4px;border-bottom:1px solid var(--line);vertical-align:top}
th{color:var(--dim);font-weight:500}
td.n{text-align:right;color:var(--dim);white-space:nowrap}
.log{display:flex;gap:8px;padding:2px 0;font-family:ui-monospace,Menlo,monospace;font-size:12px}
.log time{color:var(--dim);flex:none}
.log .msg{word-break:break-word}
.lv{font-weight:700;flex:none}
.INFO{color:var(--ok)}.WARN{color:var(--warn)}.ERROR{color:var(--bad)}.DEBUG{color:var(--dim)}
.onion{font-family:ui-monospace,Menlo,monospace;font-size:12px;word-break:break-all;color:var(--pink)}
.empty{color:var(--dim);font-size:12px}
.status-online,.status-ready{color:var(--ok)}
.status-offline,.status-failed{color:var(--bad)}
.status-connecting,.status-starting{color:var(--warn)}
.status-off{color:var(--dim)}
footer{color:var(--dim);font-size:11px;margin-top:14px;text-align:center}
</style>
</head>
<body>
<h1>🦈 GuraBot <span id="ver" class="onion"></span></h1>
<div class="sub">Panel en vivo por la red Tor · se actualiza solo</div>
<div class="chips">
<div class="chip">WhatsApp <b id="wa">—</b></div>
<div class="chip">🧅 Tor <b id="tor">—</b></div>
<div class="chip">⏱ <b id="up">—</b></div>
<div class="chip">🐟 <b id="msgs">—</b> mensajes</div>
<div class="chip">🎣 <b id="cmds">—</b> comandos</div>
</div>
<div class="grid">
<div class="card">
<h2>Rendimiento</h2>
<div class="row"><span>CPU</span><span id="cpu">—</span></div>
<div class="bar"><i id="cpuBar" style="width:0%"></i></div>
<div class="row"><span>RAM</span><span id="mem">—</span></div>
<div class="bar"><i id="memBar" style="width:0%"></i></div>
<div class="row"><span>Memoria del bot</span><span id="heap">—</span></div>
<div class="row"><span>Gorutinas</span><span id="gor">—</span></div>
<div class="row"><span>Núcleos</span><span id="cores">—</span></div>
<div class="row"><span>Carga</span><span id="load">—</span></div>
</div>
<div class="card">
<h2>Tor y tráfico onion</h2>
<div class="row"><span>Estado</span><span id="torState">—</span></div>
<div class="row"><span>Proxy</span><span id="socks">—</span></div>
<div class="row"><span>Encendido</span><span id="torUp">—</span></div>
<div class="row"><span>Consultas</span><span id="req">—</span></div>
<div class="row"><span>Fallos</span><span id="fails">—</span></div>
<div class="row"><span>Datos</span><span id="bytes">—</span></div>
<div class="row"><span>Directas (GitHub)</span><span id="direct">—</span></div>
</div>
<div class="card">
<h2>Página onion</h2>
<div class="onion" id="onion">—</div>
<div class="row" style="margin-top:10px"><span>Prueba automática</span><span id="onChk">—</span></div>
<div class="row"><span>Respuesta</span><span id="onMs">—</span></div>
<div class="row"><span>Última prueba</span><span id="onAt">—</span></div>
<div class="empty" id="onErr" style="margin-top:6px;word-break:break-word"></div>
<div class="empty" id="onDiag" style="margin-top:6px;word-break:break-word"></div>
<div class="row" style="margin-top:10px"><span>Local</span><span id="local">—</span></div>
<div class="row"><span>Iniciado</span><span id="started">—</span></div>
</div>
</div>
<div class="grid" style="margin-top:12px">
<div class="card">
<h2>Últimas consultas por Tor</h2>
<table><thead><tr><th>Hora</th><th>Destino</th><th style="text-align:right">Resp.</th><th style="text-align:right">Tiempo</th></tr></thead><tbody id="hits"></tbody></table>
</div>
<div class="card">
<h2>Descargas</h2>
<div id="dls" class="empty">No hay descargas en este momento.</div>
</div>
</div>
<div class="card" style="margin-top:12px">
<h2>Registro</h2>
<div id="logs"></div>
</div>
<footer>🦈 aaa~ · GuraBot v<span id="ver2"></span></footer>
<script>
const q = function(id){return document.getElementById(id);};
function esc(t){const d=document.createElement('div');d.textContent=t==null?'':String(t);return d.innerHTML;}
function bytes(n){if(!n)return '0 B';const u=['B','KB','MB','GB'];let i=0,v=n;while(v>=1024&&i<3){v/=1024;i++;}return v.toFixed(i?1:0)+' '+u[i];}
function dur(s){s=Math.max(0,Math.floor(s||0));const h=Math.floor(s/3600),m=Math.floor(s%3600/60),r=s%60;return (h?h+'h ':'')+(m?m+'m ':'')+r+'s';}
function bar(id,v){q(id).style.width=Math.max(0,Math.min(100,v||0))+'%';}
function chip(id,txt,cls){const e=q(id);e.textContent=txt;e.className='chip '+(cls||'');}
function render(s){
q('ver').textContent='v'+s.version;q('ver2').textContent=s.version;
const waTxt={online:'en línea',offline:'sin Internet',connecting:'conectando'}[s.whatsapp]||s.whatsapp;
chip('wa',waTxt,'status-'+s.whatsapp);
const torTxt={ready:'en línea',starting:'arrancando',failed:'error',off:'apagado'}[s.tor_state]||s.tor_state||'apagado';
chip('tor',torTxt,'status-'+s.tor_state);
q('up').textContent=dur(s.uptime);
q('msgs').textContent=s.messages;q('cmds').textContent=s.commands;
q('cpu').textContent=(s.cpu||0).toFixed(0)+'%';bar('cpuBar',s.cpu);
q('mem').textContent=(s.mem||0).toFixed(0)+'%'+(s.mem_total?' ('+bytes(s.mem_used)+' / '+bytes(s.mem_total)+')':'');bar('memBar',s.mem);
q('heap').textContent=bytes(s.heap);q('gor').textContent=s.goroutines;
q('cores').textContent=s.cores;q('load').textContent=s.load?s.load.toFixed(2):'—';
q('torState').textContent=s.tor_detail?torTxt+' · '+s.tor_detail:torTxt;
q('socks').textContent=s.socks;
q('torUp').textContent=s.tor_state==='ready'?dur(s.tor_uptime):'—';
q('req').textContent=s.req;q('fails').textContent=s.fails;
q('bytes').textContent=bytes(s.bytes);q('direct').textContent=s.direct;
q('onion').textContent=s.onion||'sin dirección todavía';
const chk=q('onChk'),chkMs=q('onMs'),chkAt=q('onAt'),chkErr=q('onErr');
if(!s.onion_msg){chk.textContent='esperando la primera prueba';chk.className='status-connecting';chkMs.textContent='—';chkAt.textContent='—';chkErr.textContent='';}
else{chk.textContent=s.onion_ok?'responde':'no responde';chk.className=s.onion_ok?'status-online':'status-offline';
chkMs.textContent=s.onion_ms?(s.onion_ms+' ms'):'—';
chkAt.textContent=s.onion_age>=0?('hace '+dur(s.onion_age)):'—';
chkErr.textContent=s.onion_ok?'':s.onion_msg;}
const dg=q('onDiag');dg.textContent=(s.onion_diag&&s.onion_diag.length)?('🔎 '+s.onion_diag.join(' · ')):'';
q('local').textContent=s.local;q('started').textContent=s.started;
const hb=q('hits');
if(!s.hits||!s.hits.length){hb.innerHTML='<tr><td colspan="4" class="empty">Todavía no hay consultas por Tor.</td></tr>';}
else{hb.innerHTML=s.hits.slice().reverse().map(function(h){return '<tr><td>'+esc(h.at)+'</td><td>'+esc(h.method)+' '+esc(h.host)+esc(h.path)+'</td><td class="n">'+(h.err?'❌':esc(h.status))+'</td><td class="n">'+h.ms+' ms</td></tr>';}).join('');}
const dl=q('dls');
if(!s.downloads||!s.downloads.length){dl.className='empty';dl.textContent='No hay descargas en este momento.';}
else{dl.className='';dl.innerHTML=s.downloads.map(function(d){return '<div class="row"><span>'+esc(d.label)+'</span><span>'+(d.failed?'❌':d.pct+'%')+'</span></div><div class="bar"><i style="width:'+Math.max(0,Math.min(100,d.pct||0))+'%"></i></div>';}).join('');}
const lg=q('logs');
if(!s.logs||!s.logs.length){lg.className='empty';lg.textContent='Sin eventos todavía.';}
else{lg.className='';lg.innerHTML=s.logs.slice().reverse().map(function(e){return '<div class="log"><time>'+esc(e.at)+'</time><span class="lv '+esc(e.level)+'">'+esc(e.level)+'</span><span class="msg">'+esc(e.scope)+': '+esc(e.msg)+'</span></div>';}).join('');}
}
async function load(){try{const r=await fetch('/api/state',{cache:'no-store'});if(!r.ok)throw 0;render(await r.json());}catch(e){q('wa').textContent='sin datos';}}
load();setInterval(load,1500);
</script>
</body>
</html>`

func handleStatusPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, statusPageHTML)
}

// inTermux dice si el bot corre dentro de Termux.
func inTermux() bool {
	if strings.Contains(os.Getenv("PREFIX"), "com.termux") {
		return true
	}
	_, err := os.Stat("/data/data/com.termux/files/usr/bin")
	return err == nil
}

// ─────────── Dependencias del sistema (se instalan solas) ───────────

const (
	// Cada cuánto se reintenta instalar una herramienta que sigue faltando.
	depsRetry = 6 * time.Hour
	// Tope de tiempo por instalación (ffmpeg es grande en un teléfono).
	depsMaxWait = 15 * time.Minute
)

var (
	depsMu    sync.Mutex
	depsTried = map[string]time.Time{}
	depsOnce  sync.Once
)

// pkgBin devuelve el binario de paquetes de Termux si existe. Fuera de Termux
// (PC, hosting) devuelve "" y el bot no intenta instalar nada.
func pkgBin() string {
	if bin, err := exec.LookPath("pkg"); err == nil {
		return bin
	}
	prefix := os.Getenv("PREFIX")
	if !strings.Contains(prefix, "com.termux") {
		return ""
	}
	for _, name := range []string{"pkg", "apt"} {
		bin := filepath.Join(prefix, "bin", name)
		if _, err := os.Stat(bin); err == nil {
			return bin
		}
	}
	return ""
}

// toolPackage dice qué paquete de Termux instala cada herramienta externa.
func toolPackage(tool string) string {
	switch filepath.Base(tool) {
	case "ffmpeg", "ffprobe":
		return "ffmpeg"
	case "termux-battery-status":
		return "termux-api"
	}
	return ""
}

// ensureDeps se llama al arrancar y lanza de fondo la instalación de lo que
// falte. `ffmpeg` es una descarga grande, así que se instala cuando un comando
// lo necesita por primera vez (ensureTool) y no al encender.
func ensureDeps() {
	if pkgBin() == "" {
		return
	}
	ensureTool("termux-battery-status")
}

// ensureTool instala de fondo el paquete que da `tool`, sin bloquear ni avisar
// al usuario. Solo actúa donde exista `pkg` (Termux), como mucho una vez cada
// depsRetry horas por herramienta, y con AUTO_INSTALL=off no hace nada.
func ensureTool(tool string) {
	if updateOff(envOr("AUTO_INSTALL", "on")) {
		return
	}
	if _, err := exec.LookPath(tool); err == nil {
		return
	}
	pkg := toolPackage(tool)
	if pkg == "" {
		return
	}
	bin := pkgBin()
	if bin == "" {
		return
	}

	depsOnce.Do(loadDepsState)

	depsMu.Lock()
	if at, ok := depsTried[tool]; ok && time.Since(at) < depsRetry {
		depsMu.Unlock()
		return
	}
	depsTried[tool] = time.Now()
	depsMu.Unlock()
	markDepTried(tool)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), depsMaxWait)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, "install", "-y", pkg)
		cmd.Env = append(os.Environ(),
			"DEBIAN_FRONTEND=noninteractive",
			"DEBCONF_NONINTERACTIVE_SEEN=true",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			depsLog("no se pudo instalar %s (%s): %v · %s", pkg, tool, err, clampText(strings.TrimSpace(string(out)), 400))
			return
		}
		if _, err := exec.LookPath(tool); err != nil {
			depsLog("%s quedó instalado, pero %s sigue sin aparecer en PATH", pkg, tool)
			return
		}
		depsLog("instalado %s (%s)", pkg, tool)
	}()
}

func depsStatePath() string {
	return filepath.Join(filepath.Dir(dbPath), "deps.state")
}

// loadDepsState recupera de disco cuándo se intentó cada instalación, para no
// repetirla en cada reinicio del bot.
func loadDepsState() {
	b, err := os.ReadFile(depsStatePath())
	if err != nil {
		return
	}
	depsMu.Lock()
	defer depsMu.Unlock()
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if ts, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
			depsTried[fields[0]] = time.Unix(ts, 0)
		}
	}
}

func markDepTried(tool string) {
	path := depsStatePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %d\n", tool, time.Now().Unix())
}

// depsLog guarda el resultado en sessions/deps.log; por consola solo aparece
// con LOG_LEVEL=DEBUG, así la instalación no molesta a nadie.
func depsLog(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if strings.EqualFold(logLevel, "DEBUG") {
		fmt.Println("📦 " + line)
	}
	path := filepath.Join(filepath.Dir(dbPath), "deps.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("2006-01-02 15:04:05"), line)
}

// ───────────────────── Apagar el bot y Termux ─────────────────────

// cmdStop apaga el bot y, en Termux, cierra la app entera. La confirmación se
// pide en la consola (y/n) y no por WhatsApp, para que no se apague por error.
func (c *msgCtx) cmdStop() {
	c.progressID = c.progress("🛑 Confirmación en la consola del bot: escribe [y] para apagar o [n] para cancelar.")
	go c.confirmStop()
}

func (c *msgCtx) confirmStop() {
	if !confirmConsole("🛑 ¿Apagar el bot y cerrar Termux? [y/N]: ", 60*time.Second) {
		c.say("✅ Cancelado. El bot sigue encendido.")
		return
	}
	fmt.Println("🛑 Apagando el bot...")
	c.say("👋 Apagando el bot y cerrando Termux...")
	time.Sleep(900 * time.Millisecond) // que el mensaje salga antes de cerrar
	c.client.Disconnect()
	closeTermux()
	os.Exit(0)
}

// confirmConsole pregunta en la consola y espera y/n. Devuelve false si no hay
// consola interactiva (nohup, servicio), si vence el tiempo o si la respuesta
// no es afirmativa: ante la duda, no se apaga nada.
func confirmConsole(prompt string, timeout time.Duration) bool {
	st, err := os.Stdin.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		fmt.Println("⌨️  Sin consola interactiva: no se puede confirmar, apagado cancelado.")
		return false
	}

	fmt.Print(prompt)
	defer fmt.Println()

	answers := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		answers <- line
	}()

	select {
	case ans := <-answers:
		return confirmsYes(ans)
	case <-time.After(timeout):
		fmt.Println("⏳ Se acabó el tiempo: apagado cancelado.")
		return false
	}
}

func confirmsYes(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "y", "yes", "s", "si", "sí", "dale", "ok":
		return true
	}
	return false
}

// closeTermux cierra la app Termux (y con ella la sesión del bot). Primero
// escribe "exit" en la terminal (como si lo tecleara el usuario), que es lo que
// cierra la sesión, y después insiste con el proceso de la app. Fuera de Termux
// no hace nada: el bot ya terminó con os.Exit.
func closeTermux() {
	sendExitToTerminal(3)
	time.Sleep(300 * time.Millisecond)

	for i := 0; i < 3; i++ {
		pid := termuxAppPID()
		if pid <= 1 {
			break
		}
		_ = syscall.Kill(pid, syscall.SIGTERM)
		time.Sleep(200 * time.Millisecond)
		_ = syscall.Kill(pid, syscall.SIGKILL)
		time.Sleep(200 * time.Millisecond)
	}

	if termuxAppPID() > 1 && strings.Contains(os.Getenv("PREFIX"), "com.termux") {
		if _, err := exec.LookPath("am"); err == nil {
			if out, err := exec.Command("am", "force-stop", "com.termux").CombinedOutput(); err != nil {
				depsLog("no se pudo cerrar Termux con am (%v): %s", err, clampText(strings.TrimSpace(string(out)), 200))
			}
		}
	}
}

// sendExitToTerminal escribe "exit" en la terminal del bot: al salir la última
// sesión, Termux se cierra. Se repite varias veces porque puede haber más de
// una sesión abierta (el bot, la shell que lo lanzó, tmux...).
func sendExitToTerminal(times int) {
	seen := map[string]bool{}
	for pid := os.Getpid(); pid > 1; pid = procParent(pid) {
		link, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/0", pid))
		if err != nil {
			continue
		}
		link = strings.TrimSuffix(strings.TrimSpace(link), " (deleted)")
		if !strings.HasPrefix(link, "/dev/pts/") || seen[link] {
			continue
		}
		seen[link] = true
		f, err := os.OpenFile(link, os.O_WRONLY, 0)
		if err != nil {
			continue
		}
		for i := 0; i < times; i++ {
			fmt.Fprint(f, "exit\n")
			time.Sleep(150 * time.Millisecond)
		}
		f.Close()
	}
}

// termuxAppPID busca el proceso de la app Termux: primero entre los ancestros
// del bot y, si no aparece (tmux desacoplado), recorriendo /proc.
func termuxAppPID() int {
	for pid := os.Getppid(); pid > 1; pid = procParent(pid) {
		if procName(pid) == "com.termux" {
			return pid
		}
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		if procName(pid) == "com.termux" {
			return pid
		}
	}
	return 0
}

func procName(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func procParent(pid int) int {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return 0
	}
	fields := strings.Fields(s[i+2:])
	if len(fields) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(fields[1])
	return ppid
}

func conexion(client *whatsmeow.Client) string {
	if client.IsConnected() && client.IsLoggedIn() {
		return "en línea"
	}
	return "desconectado"
}

func isPrefix(r rune) bool {
	if r < 128 {
		return prefixFast[r]
	}
	for _, p := range prefixes {
		if r == p {
			return true
		}
	}
	return false
}

// parsePrefixes deja solo los prefijos permitidos (#, / y !), sin repetidos.
// Si PREFIX no trae ninguno válido se usan los de por defecto.
func parsePrefixes(raw string) []rune {
	out := make([]rune, 0, len(defaultPrefixes))
	seen := make(map[rune]bool, len(defaultPrefixes))
	for _, r := range raw {
		if seen[r] || !strings.ContainsRune(defaultPrefixes, r) {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	if len(out) == 0 {
		return []rune(defaultPrefixes)
	}
	return out
}

// legacyDot acepta ".comando" (como en la documentación antigua del bot)
// cuando lo que sigue es un comando real. Así los mensajes que la gente ya
// escribe no se quedan sin respuesta tras restringir los prefijos, pero un
// texto cualquiera que empiece por punto no se interpreta como comando.
func (app *App) legacyDot(runes []rune) bool {
	if len(runes) < 2 || runes[0] != '.' {
		return false
	}
	rest := strings.TrimLeft(string(runes[1:]), trimSpaceChars)
	if rest == "" {
		return false
	}
	name := rest
	if i := strings.IndexAny(rest, trimSpaceChars); i >= 0 {
		name = rest[:i]
	}
	return app.byName[strings.ToLower(name)] != nil
}

// repliableChat indica si en el chat se puede responder: privados (incluidos
// los que usan LID) y grupos. Canales, difusiones y estados quedan fuera.
func repliableChat(j types.JID) bool {
	switch j.Server {
	case types.DefaultUserServer, types.GroupServer, "c.us", "lid":
		return true
	}
	return false
}

// botJoined indica si acaban de agregar al propio bot al grupo.
func (app *App) botJoined(v *events.GroupInfo) bool {
	if len(v.Join) == 0 || app.client.Store.ID == nil {
		return false
	}
	me := app.client.Store.ID.ToNonAD()
	for _, j := range v.Join {
		if sameUser(j, me) {
			return true
		}
	}
	return false
}

func isTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func isOwnerJID(j types.JID) bool {
	return owner != "" && digitsOnly(j.User) == owner
}

func sameUser(a, b types.JID) bool {
	return digitsOnly(a.User) != "" && digitsOnly(a.User) == digitsOnly(b.User)
}

func formatUptime(d time.Duration) string {
	d = d.Round(time.Second)
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	s := int(d.Seconds()) % 60
	if h > 0 {
		return fmt.Sprintf("%dh %dm %ds", h, m, s)
	}
	if m > 0 {
		return fmt.Sprintf("%dm %ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

func runCmd(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func exeName() string {
	if runtime.GOOS == "windows" {
		return "botgo.exe"
	}
	return "botgo"
}

func shortHash(h string) string {
	h = strings.TrimSpace(h)
	if len(h) > 7 {
		return h[:7]
	}
	return h
}

func codeBlock(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) > max {
		s = s[:max] + "…"
	}
	return "```\n" + s + "\n```"
}

func clampText(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func digitsOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "❌ "+format+"\n", args...)
	os.Exit(1)
}

// ─────────────────────── Musixmatch (letras y LRC) ───────────────────────
//
// Portado de musixmatch.mjs: el token se pide solo con token.get (app_id
// android-player-v1.0) y se reutiliza hasta que el servidor conteste 401/403.

const (
	mxmBase = "https://apic-appmobile.musixmatch.com/ws/1.1"
	mxmUA   = "Musixmatch/8.5.0 (Android 13; Pixel 7)"
	mxmApp  = "android-player-v1.0"
)

var (
	mxmGate struct {
		sync.Mutex
		token string
	}
	mxmNoise = regexp.MustCompile(`(?i)(^|\s|\()(cover|tribute|karaoke|remix|acoustic|piano|instrumental|reprise|sampler|edit)(\s|\)|$)|(^|-|\()\s*(live|demo)\b`)
)

func mxmToken() (string, error) {
	mxmGate.Lock()
	defer mxmGate.Unlock()
	if mxmGate.token != "" {
		return mxmGate.token, nil
	}
	// El endpoint del token limita por IP: se reintenta con pausa, como el original.
	u := mxmBase + "/token.get?app_id=" + mxmApp + "&format=json"
	var motivo string
	for intento := 0; intento < 2; intento++ {
		if intento > 0 {
			time.Sleep(10 * time.Second)
		}
		status, body, _, err := doRequest(http.MethodGet, u, map[string]string{
			"User-Agent":       mxmUA,
			"X-Requested-With": "com.musixmatch.android.lyrify",
		}, nil, 25*time.Second)
		if err != nil {
			motivo = err.Error()
			continue
		}
		if status != http.StatusOK {
			motivo = fmt.Sprintf("HTTP %d", status)
			continue
		}
		var out any
		if err := json.Unmarshal(body, &out); err != nil {
			motivo = "respuesta no JSON"
			continue
		}
		root := jm(out)
		tok := jtext(jm(jm(root["message"])["body"])["user_token"])
		if tok != "" && strings.Trim(tok, "0") != "" {
			mxmGate.token = tok
			return tok, nil
		}
		motivo = firstText(jtext(jm(jm(root["message"])["header"])["hint"]), "sin token")
	}
	return "", errors.New("Musixmatch no entregó token (" + firstText(motivo, "rate limit") + "); intenta más tarde")
}

// mxmCall ejecuta un endpoint del API y devuelve message.body.
func mxmCall(path string, params map[string]string) (map[string]any, error) {
	for intento := 0; intento < 2; intento++ {
		tok, err := mxmToken()
		if err != nil {
			return nil, err
		}
		q := map[string]string{"app_id": mxmApp, "usertoken": tok, "format": "json"}
		for k, v := range params {
			q[k] = v
		}
		status, body, _, err := doRequest(http.MethodGet, buildURL(mxmBase+"/"+path, q), map[string]string{"User-Agent": mxmUA}, nil, 30*time.Second)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("Musixmatch: HTTP %d", status)
		}
		var out any
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, errors.New("Musixmatch no devolvió JSON")
		}
		root := jm(out)
		header := jm(jm(root["message"])["header"])
		code := numf(header, "status_code")
		if code == 401 || code == 403 {
			mxmGate.Lock()
			mxmGate.token = ""
			mxmGate.Unlock()
			continue
		}
		if code != 200 {
			return nil, fmt.Errorf("Musixmatch: %s", firstText(jtext(header["hint"]), jtext(header["status_code"]), "error"))
		}
		return jm(jm(root["message"])["body"]), nil
	}
	return nil, errors.New("Musixmatch rechazó el token")
}

// mxmSearch devuelve hasta limit canciones con id, título, artista y álbum.
func mxmSearch(track, artist string, limit int) ([]map[string]any, error) {
	if limit < 1 {
		limit = 10
	}
	q := map[string]string{
		"page":           "1",
		"page_size":      strconv.Itoa(limit),
		"f_has_lyrics":   "1",
		"s_track_rating": "desc",
		"quorum_factor":  "1",
	}
	if track != "" {
		q["q_track"] = track
	}
	if artist != "" {
		q["q_artist"] = artist
	}
	body, err := mxmCall("track.search", q)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, item := range ja(body["track_list"]) {
		t := jm(jm(item)["track"])
		title := jtext(t["track_name"])
		if title == "" {
			continue
		}
		out = append(out, map[string]any{
			"id":     numf(t, "track_id"),
			"title":  title,
			"artist": jtext(t["artist_name"]),
			"album":  jtext(t["album_name"]),
			"noise":  mxmNoise.MatchString(title),
		})
	}
	var clean []map[string]any
	for _, m := range out {
		if m["noise"] != true {
			clean = append(clean, m)
		}
	}
	if len(clean) == 0 {
		clean = out
	}
	if len(clean) > limit {
		clean = clean[:limit]
	}
	return clean, nil
}

// mxmLyricLines convierte el cuerpo de subtítulos (JSON con tiempos) en texto y LRC.
func mxmLyricLines(raw string) (plain, lrc string) {
	var arr []any
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		return strings.TrimSpace(raw), ""
	}
	var texto []string
	var lineas []string
	for _, it := range arr {
		m := jm(it)
		txt := strings.TrimSpace(jtext(m["text"]))
		if txt == "" {
			continue
		}
		total := numf(jm(m["time"]), "total")
		if total < 0 {
			total = 0
		}
		min := int(total) / 60
		seg := int(total) % 60
		cent := int(math.Round((total - math.Floor(total)) * 100))
		if cent > 99 {
			cent = 99
		}
		texto = append(texto, txt)
		lineas = append(lineas, fmt.Sprintf("[%02d:%02d.%02d]%s", min, seg, cent, txt))
	}
	return strings.Join(texto, "\n"), strings.Join(lineas, "\n")
}

// mxmFindLyrics busca una canción y devuelve título, artista, letra plana y LRC.
func mxmFindLyrics(trackQ, artistQ string) (title, artist, plain, lrc string, err error) {
	if strings.TrimSpace(trackQ) == "" {
		return "", "", "", "", errors.New("falta el título")
	}
	body, err := mxmCall("macro.subtitles.get", map[string]string{
		"namespace":       "lyrics_synched",
		"subtitle_format": "mxm",
		"q_track":         trackQ,
		"q_artist":        artistQ,
	})
	if err != nil {
		return "", "", "", "", err
	}
	calls := jm(body["macro_calls"])
	t := jm(jm(jm(jm(calls["matcher.track.get"])["message"])["body"])["track"])
	if numf(t, "track_id") == 0 {
		return "", "", "", "", errors.New("canción no encontrada")
	}
	title = jtext(t["track_name"])
	artist = jtext(t["artist_name"])
	if subs := ja(jm(jm(jm(calls["track.subtitles.get"])["message"])["body"])["subtitle_list"]); len(subs) > 0 {
		sub := jm(jm(subs[0])["subtitle"])
		plain, lrc = mxmLyricLines(jtext(sub["subtitle_body"]))
	}
	if plain == "" {
		lyr := jm(jm(jm(jm(calls["track.lyrics.get"])["message"])["body"])["lyrics"])
		plain = strings.TrimSpace(jtext(lyr["lyrics_body"]))
	}
	if plain == "" {
		return title, artist, "", "", errors.New("Musixmatch no tiene la letra de esa canción")
	}
	return title, artist, plain, lrc, nil
}

func (c *msgCtx) cmdLRC() {
	raw, ok := c.needArg("lrc")
	if !ok {
		return
	}
	trackQ, artistQ := raw, ""
	if parts := strings.SplitN(raw, "-", 2); len(parts) == 2 {
		artistQ = strings.TrimSpace(parts[0])
		trackQ = strings.TrimSpace(parts[1])
	}
	c.reply("🎼 Buscando la letra sincronizada...")
	title, artist, _, lrc, err := mxmFindLyrics(trackQ, artistQ)
	if err != nil {
		c.fail(err)
		return
	}
	if lrc == "" {
		c.reply("🎼 «" + clampText(title, 60) + "» no tiene versión sincronizada; prueba con .letra.")
		return
	}
	name := strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>|`, r) {
			return '-'
		}
		return r
	}, firstText(artist+" - "+title, title)) + ".lrc"
	if err := c.sendDocumentFile([]byte(lrc), name, "🎼 Letra sincronizada", "application/octet-stream"); err != nil {
		c.fail(err)
	}
}

// ─────────────────────────── Bilibili (API internacional) ───────────────────────────

func biliGET(path string, params map[string]string) (map[string]any, error) {
	q := map[string]string{"s_locale": "en_US", "platform": "web"}
	for k, v := range params {
		q[k] = v
	}
	v, err := fetchJSONAny(buildURL("https://api.bilibili.tv/intl/gateway/web/v2"+path, q), map[string]string{
		"Referer": "https://www.bilibili.tv/",
		"Accept":  "application/json",
	})
	if err != nil {
		return nil, err
	}
	root := jm(v)
	if code := jtext(root["code"]); code != "" && code != "0" {
		return nil, fmt.Errorf("Bilibili: %s", firstText(jtext(root["message"]), code))
	}
	return jm(root["data"]), nil
}

func biliCards(data map[string]any) []map[string]any {
	var cards []map[string]any
	for _, m := range ja(data["modules"]) {
		for _, it := range ja(jm(m)["items"]) {
			cards = append(cards, jm(it))
		}
	}
	for _, it := range ja(data["items"]) {
		cards = append(cards, jm(it))
	}
	for _, it := range ja(data["cards"]) {
		cards = append(cards, jm(it))
	}
	return cards
}

func biliLink(card map[string]any) string {
	if aid := jtext(card["aid"]); aid != "" && aid != "0" {
		return "https://www.bilibili.tv/en/video/" + aid
	}
	if sid := jtext(card["season_id"]); sid != "" && sid != "0" {
		return "https://www.bilibili.tv/en/play/" + sid
	}
	return ""
}

func (c *msgCtx) cmdBili() {
	q, ok := c.needArg("bili")
	if !ok {
		return
	}
	data, err := biliGET("/search_v2", map[string]string{"keyword": q, "pn": "1", "ps": "8", "highlight": "0"})
	if err != nil {
		c.fail(err)
		return
	}
	cards := biliCards(data)
	if len(cards) == 0 {
		c.reply("🎬 No encontré videos de «" + clampText(q, 50) + "» en Bilibili.")
		return
	}
	lines := []string{"🎬 Bilibili: " + clampText(q, 60), ""}
	for i, card := range cards {
		if i >= 8 {
			break
		}
		title := strings.TrimSpace(jtext(card["title"]))
		if title == "" {
			continue
		}
		who := jtext(jm(card["author"])["nickname"])
		extra := []string{}
		if d := jtext(card["duration"]); d != "" {
			extra = append(extra, "⏱ "+d)
		}
		if v := jtext(card["view"]); v != "" {
			extra = append(extra, "👁 "+v)
		}
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, clampText(title, 90)))
		if who != "" || len(extra) > 0 {
			lines = append(lines, "   "+strings.TrimSpace(strings.Join(append([]string{who}, extra...), "  •  ")))
		}
		if link := biliLink(card); link != "" {
			lines = append(lines, "   "+link)
		}
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

func (c *msgCtx) cmdBiliTop() {
	data, err := biliGET("/anime/top_hits", nil)
	if err != nil {
		c.fail(err)
		return
	}
	cards := biliCards(data)
	if len(cards) == 0 {
		c.reply("🎬 Bilibili no devolvió animes en tendencia.")
		return
	}
	lines := []string{"🎬 Animes en tendencia (Bilibili)", ""}
	for i, card := range cards {
		if i >= 10 {
			break
		}
		title := strings.TrimSpace(jtext(card["title"]))
		if title == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, clampText(title, 80)))
		if link := biliLink(card); link != "" {
			lines = append(lines, "   "+link)
		}
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

// ─────────────────────────── Komikcast (datos Inertia) ───────────────────────────

var komikPageRe = regexp.MustCompile(`(?s)<[^>]+data-page="([^"]+)"[^>]*>`)

func komikProps(path string) (map[string]any, error) {
	status, body, _, err := doRequest(http.MethodGet, "https://komikcast.info"+path, map[string]string{
		"Accept": "text/html",
	}, nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("Komikcast: HTTP %d", status)
	}
	m := komikPageRe.FindSubmatch(body)
	if m == nil {
		return nil, errors.New("Komikcast no devolvió los datos de la página")
	}
	var root any
	if err := json.Unmarshal([]byte(html.UnescapeString(string(m[1]))), &root); err != nil {
		return nil, errors.New("Komikcast devolvió datos ilegibles")
	}
	return jm(jm(root)["props"]), nil
}

func komikPoster(p string) string {
	if p == "" || strings.HasPrefix(p, "http") {
		return p
	}
	return "https://komikcast.info" + p
}

func (c *msgCtx) cmdKomik() {
	args := strings.Fields(strings.TrimSpace(c.args))
	mode := "latest"
	query := ""
	if len(args) > 0 {
		switch strings.ToLower(args[0]) {
		case "ultimos", "latest", "recientes":
			mode = "latest"
		case "info", "detalle", "detail":
			mode = "detail"
			query = strings.Join(args[1:], " ")
		default:
			mode = "search"
			query = strings.Join(args, " ")
		}
	}

	if mode == "detail" {
		if query == "" {
			c.reply("Uso: .komik info <slug o enlace>")
			return
		}
		slug := strings.TrimSpace(strings.TrimSuffix(regexp.MustCompile(`(?i)^https?://[^/]+/manga/`).ReplaceAllString(query, ""), "/"))
		if i := strings.IndexAny(slug, "/?#"); i >= 0 {
			slug = slug[:i]
		}
		props, err := komikProps("/manga/" + slug)
		if err != nil {
			c.fail(err)
			return
		}
		m := jm(props["manga"])
		if jtext(m["title"]) == "" {
			c.reply("📚 No encontré el cómic «" + clampText(slug, 60) + "».")
			return
		}
		var genres []string
		for _, g := range ja(m["genres"]) {
			genres = append(genres, jtext(jm(g)["name"]))
		}
		lines := []string{"📚 " + jtext(m["title"])}
		if alt := strings.TrimSpace(jtext(m["alternative_titles"])); alt != "" {
			lines = append(lines, "🔤 "+clampText(alt, 100))
		}
		meta := []string{}
		for _, par := range [][2]string{{"type", "🏷"}, {"status", "📌"}, {"author", "✍️"}, {"release_year", "📅"}, {"rating", "⭐"}} {
			if v := strings.TrimSpace(jtext(m[par[0]])); v != "" {
				meta = append(meta, par[1]+" "+v)
			}
		}
		if len(meta) > 0 {
			lines = append(lines, strings.Join(meta, "  •  "))
		}
		if len(genres) > 0 {
			lines = append(lines, "🎭 "+strings.Join(genres, ", "))
		}
		if post := komikPoster(jtext(m["poster"])); post != "" {
			lines = append(lines, post)
		}
		if syn := strings.TrimSpace(jtext(m["synopsis"])); syn != "" {
			lines = append(lines, "", clampText(syn, 900))
		}
		chapters := ja(m["chapters"])
		if len(chapters) > 0 {
			lines = append(lines, "", "📖 Capítulos recientes:")
			for i := len(chapters) - 1; i >= 0 && i >= len(chapters)-8; i-- {
				ch := jm(chapters[i])
				num := firstText(jtext(ch["chapter_number"]), "?")
				tit := strings.TrimSpace(jtext(ch["title"]))
				lines = append(lines, "• "+num+"  "+clampText(tit, 60))
			}
		}
		c.reply(clampText(strings.Join(lines, "\n"), 3500))
		return
	}

	path := "/manga?page=1"
	if mode == "search" {
		if query == "" {
			c.reply("Uso: .komik <búsqueda>  |  .komik ultimos  |  .komik info <slug>")
			return
		}
		path = "/manga?search=" + url.QueryEscape(query) + "&page=1"
	}
	props, err := komikProps(path)
	if err != nil {
		c.fail(err)
		return
	}
	list := ja(jm(props["mangas"])["data"])
	if len(list) == 0 {
		c.reply("📚 No encontré cómics" + firstText(" de «"+clampText(query, 50)+"»", "") + ".")
		return
	}
	head := "📚 Últimos cómics (Komikcast)"
	if mode == "search" {
		head = "📚 Komikcast: " + clampText(query, 60)
	}
	lines := []string{head, ""}
	for i, it := range list {
		if i >= 10 {
			break
		}
		m := jm(it)
		title := strings.TrimSpace(jtext(m["title"]))
		if title == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, clampText(title, 80)))
		meta := []string{}
		for _, par := range [][2]string{{"type", "🏷"}, {"status", "📌"}, {"rating", "⭐"}} {
			if v := strings.TrimSpace(jtext(m[par[0]])); v != "" {
				meta = append(meta, par[1]+" "+v)
			}
		}
		if len(meta) > 0 {
			lines = append(lines, "   "+strings.Join(meta, "  •  "))
		}
		lines = append(lines, "   https://komikcast.info/manga/"+jtext(m["slug"]))
	}
	c.reply(clampText(strings.Join(lines, "\n"), 3500))
}

// ─────────────────── Tebak Gambar (preguntas con imagen) ───────────────────
//
// Portado de tebakgambar.mjs: el catálogo se pide con un token diario
// Base64("com.tebakgambar&2.0.3&AAAA-MM-DD") y cada nivel es un ZIP con un ZIP
// dentro; el nombre del archivo interno (AES-256-CBC) lleva la respuesta y la
// imagen va cifrada con ZipCrypto o WinZip AES-256.

const (
	tgCatalogAPI = "https://apis.tebakgambar.com"
	tgGameAPI    = "https://api.tebakgambar.com"
	tgAESKey     = "c670c13c2af975f1f72e19692cd70998"
	tgAESIV      = "fedcba3450126789"
)

var tgHeaders = map[string]string{
	"User-Agent": "Dart/3.5 (dart:io)",
	"x-os":       "android",
	"x-app":      "tebakgambar-v2.0.3",
	"Accept":     "application/json",
}

type tgQuestion struct {
	ID       int
	Level    int
	Type     string
	Answer   string
	Image    []byte
	ImageURL string
}

type tgLevel struct {
	Level int
	Title string
	Zip   string
}

var tgCatalogGate struct {
	sync.Mutex
	day    string
	levels []tgLevel
}

func tgCatalog() ([]tgLevel, error) {
	day := time.Now().Format("2006-01-02")
	tgCatalogGate.Lock()
	defer tgCatalogGate.Unlock()
	if tgCatalogGate.day == day && len(tgCatalogGate.levels) > 0 {
		return tgCatalogGate.levels, nil
	}
	token := strings.TrimRight(base64.StdEncoding.EncodeToString([]byte("com.tebakgambar&2.0.3&"+day)), "=")
	v, err := fetchJSONAny(tgCatalogAPI+"/v4/SoalReguler/get/"+token, tgHeaders)
	if err != nil {
		return nil, err
	}
	root := jm(v)
	if code := jtext(root["code"]); code != "200" {
		return nil, fmt.Errorf("Tebak Gambar: %s", firstText(jtext(root["message"]), code))
	}
	var levels []tgLevel
	for _, it := range ja(root["data"]) {
		m := jm(it)
		lv, _ := strconv.Atoi(jtext(m["SoalRegulerID"]))
		if lv == 0 {
			continue
		}
		levels = append(levels, tgLevel{Level: lv, Title: firstText(jtext(m["Title"]), fmt.Sprintf("Nivel %d", lv)), Zip: jtext(m["ZipLevelURL"])})
	}
	if len(levels) == 0 {
		return nil, errors.New("Tebak Gambar no devolvió niveles")
	}
	sort.Slice(levels, func(i, j int) bool { return levels[i].Level < levels[j].Level })
	tgCatalogGate.day = day
	tgCatalogGate.levels = levels
	return levels, nil
}

func tgLevelQuestions(zipURL string, withImages bool) ([]tgQuestion, error) {
	status, buf, _, err := doRequest(http.MethodGet, zipURL, tgHeaders, nil, 60*time.Second)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("Tebak Gambar: HTTP %d al bajar el nivel", status)
	}
	entries, err := tgZipEntries(buf)
	if err != nil {
		return nil, err
	}
	var out []tgQuestion
	for _, e := range entries {
		if !strings.HasSuffix(strings.ToLower(e.name), ".zip") {
			continue
		}
		inner, err := tgZipExtract(buf, e, nil)
		if err != nil {
			continue
		}
		innerEntries, err := tgZipEntries(inner)
		if err != nil || len(innerEntries) == 0 {
			continue
		}
		ie := innerEntries[0]
		q, err := tgDecodeName(ie.name)
		if err != nil {
			continue
		}
		if withImages {
			pw := tgMD5(strconv.Itoa(q.ID) + tgAESKey)
			if img, err := tgZipExtract(inner, ie, []byte(pw)); err == nil {
				q.Image = img
			}
		}
		out = append(out, q)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// tgEventQuestions recorre el endpoint de eventos excluyendo los ids ya vistos.
func tgEventQuestions(eventID string, max int) ([]tgQuestion, error) {
	if max <= 0 {
		max = 30
	}
	base := tgGameAPI + "/v1/game/event/" + url.PathEscape(eventID) + "/questions"
	seen := map[string]bool{}
	var out []tgQuestion
	var exclude []string
	for len(out) < max {
		u := base
		if len(exclude) > 0 {
			u += "/" + strings.Join(exclude, ",")
		}
		v, err := fetchJSONAny(u, tgHeaders)
		if err != nil {
			return nil, err
		}
		list := ja(jm(v)["data"])
		if len(list) == 0 {
			break
		}
		q := jm(list[0])
		id := jtext(q["id"])
		if id == "" || seen[id] {
			break
		}
		seen[id] = true
		exclude = append(exclude, id)
		num := 0
		if img := jtext(q["soal_image_url"]); img != "" {
			if m := regexp.MustCompile(`/(\d+)\.`).FindStringSubmatch(img); m != nil {
				num, _ = strconv.Atoi(m[1])
			}
		}
		out = append(out, tgQuestion{
			ID:       int(numf(q, "id")),
			Type:     firstText(jtext(q["type"]), "evento"),
			Answer:   strings.TrimSpace(jtext(q["jawaban"])),
			ImageURL: jtext(q["soal_image_url"]),
			Level:    num,
		})
	}
	return out, nil
}

type tgGame struct {
	level   int
	title   string
	answers []string
	current int
}

var tgGames struct {
	sync.Mutex
	byChat map[string]*tgGame
}

func tgSetGame(chat string, g *tgGame) {
	tgGames.Lock()
	defer tgGames.Unlock()
	if tgGames.byChat == nil {
		tgGames.byChat = map[string]*tgGame{}
	}
	tgGames.byChat[chat] = g
}

func tgGetGame(chat string) *tgGame {
	tgGames.Lock()
	defer tgGames.Unlock()
	return tgGames.byChat[chat]
}

func (c *msgCtx) cmdTebakGambar() {
	args := strings.Fields(strings.TrimSpace(c.args))
	mode := "normal"
	levelNum := 0
	questionNum := 0
	eventID := ""

	if len(args) > 0 {
		switch strings.ToLower(args[0]) {
		case "evento", "event", "eventos":
			mode = "evento"
			if len(args) > 1 {
				eventID = args[1]
			}
			if len(args) > 2 {
				questionNum, _ = strconv.Atoi(args[2])
			}
		default:
			levelNum, _ = strconv.Atoi(args[0])
			if len(args) > 1 {
				questionNum, _ = strconv.Atoi(args[1])
			}
			if levelNum <= 0 {
				c.reply("Uso: " + c.app.findCommand("tebakgambar").usage)
				return
			}
		}
	}

	c.reply("🧩 Preparando el reto...")

	if mode == "evento" {
		if eventID == "" {
			v, err := fetchJSONAny(tgGameAPI+"/v1/game/event", tgHeaders)
			if err != nil {
				c.fail(err)
				return
			}
			var ids []string
			var titles []string
			for _, ev := range ja(jm(jm(v)["data"])["event"]) {
				m := jm(ev)
				if id := jtext(m["id"]); id != "" {
					ids = append(ids, id)
					titles = append(titles, jtext(m["title_event"]))
				}
			}
			if len(ids) == 0 {
				c.reply("🧩 No hay eventos activos ahora mismo; usa .tebakgambar <nivel>.")
				return
			}
			pick := rand.IntN(len(ids))
			eventID = ids[pick]
			c.reply("🧩 Evento: *" + clampText(titles[pick], 60) + "*")
		}
		qs, err := tgEventQuestions(eventID, 40)
		if err != nil {
			c.fail(err)
			return
		}
		qs = tgFilterAnswered(qs)
		if len(qs) == 0 {
			c.reply("🧩 Ese evento no devolvió preguntas.")
			return
		}
		idx := questionNum - 1
		if idx < 0 || idx >= len(qs) {
			idx = rand.IntN(len(qs))
		}
		q := qs[idx]
		answers := make([]string, 0, len(qs))
		for _, it := range qs {
			answers = append(answers, it.Answer)
		}
		tgSetGame(c.chatKey, &tgGame{level: 0, title: "Evento " + eventID, answers: answers, current: idx})
		caption := fmt.Sprintf("🧩 Tebak Gambar (%s) — pregunta %d/%d\n🤔 ¿Qué muestra la imagen?\n💡 .jawab para ver la respuesta", "evento", idx+1, len(qs))
		if q.ImageURL != "" {
			if err := c.sendImageURL(q.ImageURL, caption); err != nil {
				c.fail(err)
			}
			return
		}
		c.reply(caption + "\n\n(La imagen no está disponible, pero la respuesta es: " + q.Answer + ")")
		return
	}

	levels, err := tgCatalog()
	if err != nil {
		c.fail(err)
		return
	}
	meta := levels[rand.IntN(len(levels))]
	if levelNum > 0 {
		found := false
		for _, l := range levels {
			if l.Level == levelNum {
				meta = l
				found = true
				break
			}
		}
		if !found {
			c.reply("🧩 Ese nivel no existe; hay hasta el " + strconv.Itoa(levels[len(levels)-1].Level) + ".")
			return
		}
	}
	qs, err := tgLevelQuestions(meta.Zip, true)
	if err != nil {
		c.fail(err)
		return
	}
	qs = tgFilterAnswered(qs)
	if len(qs) == 0 {
		c.reply("🧩 No pude leer las preguntas de ese nivel.")
		return
	}
	idx := questionNum - 1
	if idx < 0 || idx >= len(qs) {
		idx = rand.IntN(len(qs))
	}
	q := qs[idx]
	answers := make([]string, 0, len(qs))
	for _, it := range qs {
		answers = append(answers, it.Answer)
	}
	tgSetGame(c.chatKey, &tgGame{level: meta.Level, title: meta.Title, answers: answers, current: idx})
	caption := fmt.Sprintf("🧩 %s — pregunta %d/%d\n🤔 ¿Qué muestra la imagen?\n💡 .jawab para ver la respuesta", meta.Title, idx+1, len(qs))
	if len(q.Image) > 0 {
		if err := c.sendMediaItem(mediaItem{data: q.Image, mime: "image/png", caption: caption}); err != nil {
			c.fail(err)
		}
		return
	}
	c.reply(caption + "\n\n(Sin imagen, la respuesta es: " + q.Answer + ")")
}

func tgFilterAnswered(qs []tgQuestion) []tgQuestion {
	var out []tgQuestion
	for _, q := range qs {
		if strings.TrimSpace(q.Answer) == "" {
			continue
		}
		if len(q.Image) == 0 && q.ImageURL == "" && q.Level == 0 && q.ID == 0 {
			continue
		}
		out = append(out, q)
	}
	return out
}

func (c *msgCtx) cmdJawab() {
	g := tgGetGame(c.chatKey)
	if g == nil || len(g.answers) == 0 {
		c.reply("🤷 No hay ningún tebak gambar activo; empieza con .tebakgambar")
		return
	}
	if g.current < 0 || g.current >= len(g.answers) {
		c.reply("🤷 No tengo la respuesta de esa pregunta.")
		return
	}
	title := firstText(g.title, "Tebak Gambar")
	c.reply(fmt.Sprintf("✅ %s — respuesta %d: *%s*", title, g.current+1, g.answers[g.current]))
}

// ── ZIP con contraseña (ZipCrypto y WinZip AES) ──

var tgCRCTable = func() [256]uint32 {
	var t [256]uint32
	for i := 0; i < 256; i++ {
		c := uint32(i)
		for k := 0; k < 8; k++ {
			if c&1 != 0 {
				c = 0xedb88320 ^ (c >> 1)
			} else {
				c >>= 1
			}
		}
		t[i] = c
	}
	return t
}()

func tgMD5(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

type tgZipEntry struct {
	name        string
	flags       uint16
	method      uint16
	compSize    uint32
	localOff    uint32
	aesStrength byte
	aesMethod   uint16
}

func tgZipEntries(buf []byte) ([]tgZipEntry, error) {
	if len(buf) < 22 {
		return nil, errors.New("ZIP vacío")
	}
	limit := len(buf) - 65557
	if limit < 0 {
		limit = 0
	}
	eocd := -1
	for i := len(buf) - 22; i >= limit; i-- {
		if binary.LittleEndian.Uint32(buf[i:]) == 0x06054b50 {
			eocd = i
			break
		}
	}
	if eocd < 0 {
		return nil, errors.New("ZIP sin directorio")
	}
	count := int(binary.LittleEndian.Uint16(buf[eocd+10:]))
	cd := int(binary.LittleEndian.Uint32(buf[eocd+16:]))
	var entries []tgZipEntry
	for i := 0; i < count; i++ {
		if cd+46 > len(buf) || binary.LittleEndian.Uint32(buf[cd:]) != 0x02014b50 {
			return nil, errors.New("directorio ZIP inválido")
		}
		nameLen := int(binary.LittleEndian.Uint16(buf[cd+28:]))
		extraLen := int(binary.LittleEndian.Uint16(buf[cd+30:]))
		commentLen := int(binary.LittleEndian.Uint16(buf[cd+32:]))
		if cd+46+nameLen > len(buf) {
			return nil, errors.New("entrada ZIP inválida")
		}
		e := tgZipEntry{
			name:     string(buf[cd+46 : cd+46+nameLen]),
			flags:    binary.LittleEndian.Uint16(buf[cd+8:]),
			method:   binary.LittleEndian.Uint16(buf[cd+10:]),
			compSize: binary.LittleEndian.Uint32(buf[cd+20:]),
			localOff: binary.LittleEndian.Uint32(buf[cd+42:]),
		}
		extra := buf[cd+46+nameLen:]
		if extraLen < len(extra) {
			extra = extra[:extraLen]
		}
		for off := 0; off+4 <= len(extra); {
			id := binary.LittleEndian.Uint16(extra[off:])
			size := int(binary.LittleEndian.Uint16(extra[off+2:]))
			if id == 0x9901 && size >= 7 && off+4+size <= len(extra) {
				e.aesStrength = extra[off+8]
				e.aesMethod = binary.LittleEndian.Uint16(extra[off+9:])
			}
			off += 4 + size
		}
		entries = append(entries, e)
		cd += 46 + nameLen + extraLen + commentLen
	}
	return entries, nil
}

func tgZipExtract(buf []byte, e tgZipEntry, password []byte) ([]byte, error) {
	off := int(e.localOff)
	if off+30 > len(buf) || binary.LittleEndian.Uint32(buf[off:]) != 0x04034b50 {
		return nil, errors.New("cabecera ZIP inválida")
	}
	nameLen := int(binary.LittleEndian.Uint16(buf[off+26:]))
	extraLen := int(binary.LittleEndian.Uint16(buf[off+28:]))
	start := off + 30 + nameLen + extraLen
	end := start + int(e.compSize)
	if end > len(buf) {
		return nil, errors.New("datos ZIP truncados")
	}
	payload := buf[start:end]
	method := e.method
	if method == 99 {
		out, err := tgWinZipAES(payload, password, e.aesStrength)
		if err != nil {
			return nil, err
		}
		payload = out
		method = e.aesMethod
		if method == 0 {
			method = 8
		}
	} else if e.flags&1 != 0 {
		payload = tgZipCrypto(payload, password)
	}
	switch method {
	case 0:
		return payload, nil
	case 8:
		r := flate.NewReader(bytes.NewReader(payload))
		defer r.Close()
		out, err := io.ReadAll(io.LimitReader(r, 32<<20))
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	return nil, fmt.Errorf("método ZIP %d no soportado", method)
}

func tgZipCrypto(data, password []byte) []byte {
	k0, k1, k2 := uint32(0x12345678), uint32(0x23456789), uint32(0x34567890)
	update := func(b byte) {
		k0 = (k0 >> 8) ^ tgCRCTable[byte(k0)^b]
		k1 = (k1 + uint32(k0&0xff)) * 134775813
		k1++
		k2 = (k2 >> 8) ^ tgCRCTable[byte(k2)^byte(k1>>24)]
	}
	for _, b := range password {
		update(b)
	}
	out := make([]byte, 0, len(data))
	for _, b := range data {
		temp := k2 | 2
		plain := b ^ byte((temp*(temp^1)>>8)&0xff)
		update(plain)
		out = append(out, plain)
	}
	if len(out) <= 12 {
		return nil
	}
	return out[12:]
}

func tgPBKDF2SHA1(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha1.New, password)
	hashLen := prf.Size()
	blocks := (keyLen + hashLen - 1) / hashLen
	derived := make([]byte, 0, blocks*hashLen)
	var buf [4]byte
	u := make([]byte, hashLen)
	for block := 1; block <= blocks; block++ {
		prf.Reset()
		prf.Write(salt)
		binary.BigEndian.PutUint32(buf[:], uint32(block))
		prf.Write(buf[:])
		t := prf.Sum(nil)
		copy(u, t)
		for n := 2; n <= iter; n++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for i := range t {
				t[i] ^= u[i]
			}
		}
		derived = append(derived, t...)
	}
	return derived[:keyLen]
}

// tgAESCTRLittle usa el contador little-endian que espera WinZip AES.
func tgAESCTRLittle(key, data []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	counter := make([]byte, 16)
	stream := make([]byte, 16)
	out := make([]byte, len(data))
	for off := 0; off < len(data); off += 16 {
		for j := 0; j < 16; j++ {
			counter[j]++
			if counter[j] != 0 {
				break
			}
		}
		block.Encrypt(stream, counter)
		n := len(data) - off
		if n > 16 {
			n = 16
		}
		for j := 0; j < n; j++ {
			out[off+j] = data[off+j] ^ stream[j]
		}
	}
	return out, nil
}

func tgWinZipAES(data, password []byte, strength byte) ([]byte, error) {
	keyLen := 32
	switch strength {
	case 1:
		keyLen = 16
	case 2:
		keyLen = 24
	}
	saltLen := keyLen / 2
	if len(data) < saltLen+12 {
		return nil, errors.New("datos AES truncados")
	}
	salt := data[:saltLen]
	verify := data[saltLen : saltLen+2]
	ciphertext := data[saltLen+2 : len(data)-10]
	tag := data[len(data)-10:]
	derived := tgPBKDF2SHA1(password, salt, 1000, keyLen*2+2)
	if !hmac.Equal(derived[keyLen*2:], verify) {
		return nil, errors.New("contraseña AES incorrecta")
	}
	mac := hmac.New(sha1.New, derived[keyLen:keyLen*2])
	mac.Write(ciphertext)
	if !hmac.Equal(mac.Sum(nil)[:10], tag) {
		return nil, errors.New("firma AES inválida")
	}
	return tgAESCTRLittle(derived[:keyLen], ciphertext)
}

// tgDecodeName descifra el nombre de la entrada (lleva la respuesta).
func tgDecodeName(hexName string) (tgQuestion, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(hexName))
	if err != nil {
		return tgQuestion{}, err
	}
	block, err := aes.NewCipher([]byte(tgAESKey))
	if err != nil {
		return tgQuestion{}, err
	}
	n := len(raw) / 16 * 16
	if n == 0 {
		return tgQuestion{}, errors.New("nombre cifrado inválido")
	}
	out := make([]byte, n)
	cipher.NewCBCDecrypter(block, []byte(tgAESIV)).CryptBlocks(out, raw[:n])
	name := strings.TrimRight(string(out), "\x00")
	name = regexp.MustCompile(`(?i)\.(png|jpg|jpeg)$`).ReplaceAllString(name, "")
	parts := strings.Split(name, "#")
	if len(parts) < 4 {
		return tgQuestion{}, errors.New("nombre con formato desconocido")
	}
	id, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
	level, _ := strconv.Atoi(strings.TrimSpace(parts[2]))
	return tgQuestion{
		ID:     id,
		Level:  level,
		Type:   strings.TrimSpace(parts[1]),
		Answer: strings.TrimSpace(strings.Join(parts[3:], "#")),
	}, nil
}
