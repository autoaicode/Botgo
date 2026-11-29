// Bot de WhatsApp en un solo archivo (Go + whatsmeow).
//
// Al arrancar sin sesión pregunta el número por consola y muestra el código de
// vinculación de 8 caracteres. La sesión se guarda en ./sessions/ y en los
// siguientes arranques se reconecta sola desde ahí.
//
// Variables de entorno opcionales:
//
//	PHONE            número con código de país, solo dígitos (evita la pregunta)
//	PREFIX           prefijo(s) de comandos (por defecto ".!/#")
//	DB_PATH          archivo de sesión SQLite (por defecto sessions/botgo.db)
//	OWNER_NUMBER     número del dueño (obligatorio para .update restringido)
//	LOG_LEVEL        DEBUG, INFO, WARN o ERROR (por defecto ERROR)
//	WARN_LIMIT       avisos antes de expulsar (por defecto 3)
//	AI_API_KEY       clave de la API de IA (si falta, .ai queda desactivado)
//	AI_BASE_URL      base OpenAI-compatible (por defecto https://api.z.ai/api/paas/v4)
//	AI_MODEL         modelo por defecto (por defecto glm-4.5-air)
//	AI_MODELS        modelos permitidos, separados por coma
//	AI_DAILY_LIMIT   usos de .ai por usuario y día (por defecto 30)
package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/KarpelesLab/gowebp"
	"github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"
)

const (
	botName    = "BotGo"
	botVersion = "1.5.0"
	githubRepo = "autoaicode/Botgo"

	// Rendimiento: mensajes procesados en paralelo y tamaño de la cola.
	workerCount = 8
	queueSize   = 512

	// Retraso humano antes de contestar (aleatorio entre estos dos valores).
	minReplyDelay = 2 * time.Second
	maxReplyDelay = 5 * time.Second

	sessionDir = "sessions"

	welcomeDefault = "👋 ¡Bienvenido {nombre} a *{grupo}*!"
	menuPerPage    = 10
	maxMediaCache  = 300

	// Descargas: límites para no reventar los datos ni la RAM del teléfono.
	maxAudioSize    = 16 << 20
	maxVideoSize    = 50 << 20
	maxAudioDur     = 15 * time.Minute
	maxVideoDur     = 15 * time.Minute
	downloadTimeout = 5 * time.Minute
	maxDownloads    = 2
)

var (
	startTime = time.Now()

	phone    = digitsOnly(os.Getenv("PHONE"))
	owner    = digitsOnly(os.Getenv("OWNER_NUMBER"))
	dbPath   = envOr("DB_PATH", filepath.Join(sessionDir, "botgo.db"))
	logLevel = envOr("LOG_LEVEL", "ERROR")
	prefixes = []rune(envOr("PREFIX", ".!/#"))
	warnMax  = envInt("WARN_LIMIT", 3)

	aiKey        = strings.TrimSpace(os.Getenv("AI_API_KEY"))
	aiBase       = strings.TrimRight(envOr("AI_BASE_URL", "https://api.z.ai/api/paas/v4"), "/")
	aiModel      = envOr("AI_MODEL", "glm-4.5-air")
	aiModels     = splitList(envOr("AI_MODELS", "glm-4.5-air,glm-4.6"))
	aiDailyLimit = envInt("AI_DAILY_LIMIT", 30)

	httpClient = &http.Client{Timeout: 20 * time.Second}

	ytdlpPath    = envOr("YTDLP_PATH", "yt-dlp")
	ytdlpCookies = strings.TrimSpace(os.Getenv("YTDLP_COOKIES"))

	// Solo hace falta si el repositorio es privado: .update no puede bajar la
	// release sin autenticarse. En un repo público se deja vacío.
	githubToken = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))

	// Descargas concurrentes máximas (protege datos y CPU del teléfono).
	downloadSem = make(chan struct{}, maxDownloads)

	// Lookup O(1) de prefijos ASCII (el caso normal) sin recorrer el slice.
	prefixFast [128]bool

	jobs chan *events.Message
)

func init() {
	for _, p := range prefixes {
		if p < 128 {
			prefixFast[p] = true
		}
	}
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

	if runtime.GOOS == "android" {
		fmt.Println("📱 Termux detectado. Para dejarlo encendido: `termux-wake-lock` (y desactiva la optimización de batería para Termux).")
	}

	ctx := context.Background()
	logger := waLog.Stdout("wa", logLevel, true)

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		fatal("no se pudo crear la carpeta de sesión %q: %v", filepath.Dir(dbPath), err)
	}
	if err := os.MkdirAll(downloadRoot(), 0o700); err != nil {
		fatal("no se pudo crear la carpeta de descargas %q: %v", downloadRoot(), err)
	}
	cleanOldDownloads()

	if _, err := exec.LookPath(ytdlpPath); err != nil {
		fmt.Println("⚠️  yt-dlp no encontrado: .play y .video avisarán que hay que instalarlo (ver README).")
	}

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
	startWorkers(app)

	if aiKey != "" && !aiModelAllowed() {
		fmt.Printf("⚠️  AI_MODEL=%q no está en AI_MODELS (%s); .ai quedará desactivado.\n", aiModel, strings.Join(aiModels, ", "))
	}

	if client.Store.ID == nil {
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
		fmt.Printf("📱 Sesión encontrada (%s) en %s. Reconectando...\n", client.Store.ID.User, dbPath)
		if err := client.Connect(); err != nil {
			fatal("no se pudo conectar con WhatsApp: %v", err)
		}
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	close(jobs)
	client.Disconnect()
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

// aiTake cuenta un uso de .ai y devuelve (usos de hoy, permitido).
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

func (app *App) aiTake(user string) (int, bool) {
	day := time.Now().Format("2006-01-02")
	app.exec(`INSERT INTO ai_uso (usuario, dia, total) VALUES (?, ?, 1)
		ON CONFLICT(usuario, dia) DO UPDATE SET total = total + 1`, user, day)
	var total int
	if err := app.db.QueryRow(`SELECT total FROM ai_uso WHERE usuario = ? AND dia = ?`, user, day).Scan(&total); err != nil {
		return 0, false
	}
	return total, total <= aiDailyLimit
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

// ─────────────────────────── Eventos ───────────────────────────

func (app *App) onEvent(evt any) {
	switch v := evt.(type) {
	case *events.Connected:
		fmt.Println("✅ Conectado a WhatsApp.")

	case *events.Message:
		if m := v.Message; m != nil {
			if m.GetImageMessage() != nil || m.GetVideoMessage() != nil {
				app.media.put(v.Info.ID, m)
			}
		}
		select {
		case jobs <- v:
		case <-time.After(time.Second):
			fmt.Println("⚠️  Cola de mensajes llena, se descartó uno.")
		}

	case *events.GroupInfo:
		if len(v.Join) > 0 {
			go app.welcomeJoin(v)
		}

	case *events.LoggedOut:
		fmt.Printf("⚠️  Sesión cerrada desde el teléfono. Borra %s y vuelve a vincular.\n", dbPath)
	}
}

// startWorkers limita la concurrencia: ninguna ráfaga de mensajes puede crear
// goroutines sin control ni tumbar la memoria del bot.
func startWorkers(app *App) {
	jobs = make(chan *events.Message, queueSize)
	for range workerCount {
		go func() {
			for evt := range jobs {
				func() {
					defer func() {
						if r := recover(); r != nil {
							fmt.Println("⚠️  Error procesando un mensaje:", r)
						}
					}()
					app.handleMessage(evt)
				}()
			}
		}()
	}
}

func (app *App) handleMessage(evt *events.Message) {
	info := evt.Info
	if info.IsFromMe || evt.Message == nil {
		return
	}
	chat := info.Chat
	if chat.String() == "status@broadcast" || chat.Server == types.BroadcastServer {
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

	isGroup := chat.Server == types.GroupServer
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

	runes := []rune(text)
	isCmd := len(runes) >= 2 && isPrefix(runes[0])

	if !isCmd {
		if r, ok := app.autoReplyFind(chat, text); ok && strings.TrimSpace(text) != "" {
			c.reply(r)
		}
		return
	}

	rest := string(runes[1:])
	cmdName := rest
	if i := strings.IndexByte(rest, ' '); i >= 0 {
		cmdName = rest[:i]
	}
	c.args = strings.TrimSpace(rest[len(cmdName):])
	c.cmd = strings.ToLower(strings.TrimSpace(cmdName))
	if c.cmd == "" || strings.ContainsAny(c.cmd, "\n\t") {
		return
	}

	if isGroup {
		if !c.state.activo && c.cmd != "on" && c.cmd != "off" {
			return
		}
		if c.state.silenced[c.userKey] && c.cmd != "unmute" {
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

	text    string
	cmd     string
	args    string
	delayed bool
	reply   func(string)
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
	add(&command{name: "menu", aliases: []string{"comandos"}, usage: ".menu [página]",
		desc: "Lista de comandos", cat: "General", run: (*msgCtx).cmdMenu})
	add(&command{name: "help", aliases: []string{"ayuda"}, usage: ".help <comando>",
		desc: "Detalle y uso de un comando", cat: "General", run: (*msgCtx).cmdHelp})
	add(&command{name: "ping", aliases: []string{"pong"}, usage: ".ping",
		desc: "Latencia y estado del bot", cat: "General", run: (*msgCtx).cmdPing})
	add(&command{name: "update", aliases: []string{"actualizar"}, usage: ".update",
		desc: "Actualiza el bot a la última versión", cat: "General", ownerOnly: true, run: (*msgCtx).cmdUpdate})

	// Stickers y utilidades
	add(&command{name: "sticker", aliases: []string{"s", "stiker"}, usage: ".sticker (responde a una imagen o video)",
		desc: "Convierte imagen o video en sticker", cat: "Multimedia", run: (*msgCtx).cmdSticker})
	add(&command{name: "play", aliases: []string{"mp3", "audio", "song"}, usage: ".play <texto o enlace>",
		desc: "Descarga audio MP3 (YouTube/TikTok/Facebook)", cat: "Descargas", run: (*msgCtx).cmdPlay})
	add(&command{name: "video", aliases: []string{"mp4", "dl"}, usage: ".video <enlace> [360|480|720]",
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
}

func (app *App) findCommand(name string) *command {
	return app.byName[strings.ToLower(strings.TrimSpace(name))]
}

// ─────────────────────────── Comandos: general ───────────────────────────

func (c *msgCtx) cmdMenu() {
	page := 1
	if n, err := strconv.Atoi(strings.TrimSpace(c.args)); err == nil && n > 0 {
		page = n
	}
	text, _ := c.app.menuPage(page, c.info.PushName)
	c.reply(text)
}

func (app *App) menuPage(page int, name string) (string, int) {
	var pages [][]string
	var cur []string
	count := 0
	lastCat := ""

	for _, cmd := range app.cmds {
		if cmd.cat != lastCat {
			if count >= menuPerPage {
				pages = append(pages, cur)
				cur, count = nil, 0
			}
			cur = append(cur, "╭─ "+cmd.cat)
			lastCat = cmd.cat
		}
		if count >= menuPerPage {
			pages = append(pages, cur)
			cur, count = nil, 0
		}
		cur = append(cur, fmt.Sprintf("┃ %s%s — %s", string(prefixes[0]), cmd.name, cmd.desc))
		count++
	}
	if len(cur) > 0 {
		pages = append(pages, cur)
	}
	if len(pages) == 0 {
		return "No hay comandos.", 1
	}
	if page > len(pages) {
		page = len(pages)
	}

	if name == "" {
		name = "amigo"
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "╭━━━〔 🤖 %s v%s 〕━━━⬣\n", botName, botVersion)
	fmt.Fprintf(&sb, "┃ 👤 Hola, %s\n", clampText(name, 40))
	fmt.Fprintf(&sb, "┃ 🔑 Prefijo: %s   ·   Página %d/%d\n", string(prefixes[0]), page, len(pages))
	sb.WriteString("╰━━━━━━━━━━━━━━━━━━⬣\n\n")
	sb.WriteString(strings.Join(pages[page-1], "\n"))
	sb.WriteString("\n\n╰━━━━━━━━━━━━━━━━━━⬣\n")
	sb.WriteString(fmt.Sprintf("💡 %shelp <comando> para ver el detalle.", string(prefixes[0])))
	if page < len(pages) {
		sb.WriteString(fmt.Sprintf("\n📄 Siguiente página: %smenu %d", string(prefixes[0]), page+1))
	}
	return sb.String(), len(pages)
}

func (c *msgCtx) cmdHelp() {
	name := strings.TrimPrefix(strings.TrimSpace(c.args), string(prefixes[0]))
	if name == "" {
		c.reply(fmt.Sprintf("Uso: %shelp <comando>\nEjemplo: %shelp sticker", string(prefixes[0]), string(prefixes[0])))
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
	fmt.Fprintf(&sb, "📖 *%s*\n\n", cmd.name)
	fmt.Fprintf(&sb, "• Descripción: %s\n", cmd.desc)
	fmt.Fprintf(&sb, "• Uso: %s\n", cmd.usage)
	fmt.Fprintf(&sb, "• Categoría: %s\n", cmd.cat)
	fmt.Fprintf(&sb, "• Permisos: %s\n", perm)
	if len(cmd.aliases) > 0 {
		fmt.Fprintf(&sb, "• Alias: %s\n", strings.Join(cmd.aliases, ", "))
	}
	c.reply(sb.String())
}

func (c *msgCtx) cmdPing() {
	start := time.Now()
	if _, err := sendText(c.client, c.chat, "🏓 Midiendo latencia..."); err != nil {
		return
	}
	latency := time.Since(start)
	c.reply(fmt.Sprintf(
		"🏓 *Pong!*\n\n• Latencia: *%d ms*\n• Uptime: *%s*\n• Versión: *v%s*\n• Conexión: *%s*\n• Go: *%s*",
		latency.Milliseconds(),
		formatUptime(time.Since(startTime)),
		botVersion,
		conexion(c.client),
		runtime.Version(),
	))
}

func (c *msgCtx) cmdUpdate() {
	if owner != "" && !isOwnerJID(c.sender) {
		c.reply("⛔ Solo el dueño del bot puede actualizarlo.")
		return
	}

	root, err := os.Getwd()
	if err != nil {
		c.reply("❌ No pude obtener la carpeta del bot: " + err.Error())
		return
	}

	c.reply("🔄 Buscando la versión más reciente...")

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

	pullOut, err := runCmd(root, "git", "pull", "--ff-only")
	if err != nil {
		c.reply("❌ Error al descargar la actualización:\n" + codeBlock(pullOut+"\n"+err.Error(), 900))
		return
	}

	after, _ := runCmd(root, "git", "rev-parse", "HEAD")
	if strings.TrimSpace(before) == strings.TrimSpace(after) {
		c.reply(fmt.Sprintf("✅ Ya estás en la versión más reciente (v%s, %s).", botVersion, shortHash(after)))
		return
	}

	c.reply("📦 Código nuevo descargado. Compilando...")

	if out, err := runCmd(root, goBin, "mod", "tidy"); err != nil {
		c.reply("❌ Error al preparar dependencias:\n" + codeBlock(out+"\n"+err.Error(), 900))
		return
	}

	newBin := filepath.Join(root, exeName()+".new")
	if out, err := runCmd(root, goBin, "build", "-trimpath", "-ldflags", "-s -w", "-o", newBin, "."); err != nil {
		_ = os.Remove(newBin)
		c.reply("❌ Error al compilar la nueva versión:\n" + codeBlock(out+"\n"+err.Error(), 900))
		return
	}

	restartPath := filepath.Join(root, exeName())
	if err := os.Rename(newBin, restartPath); err != nil {
		restartPath = newBin
	}

	c.reply(fmt.Sprintf("✅ Actualizado al último commit (%s).\n\n♻️ Reiniciando el bot...", shortHash(after)))
	time.Sleep(500 * time.Millisecond)

	if err := restartSelf(restartPath); err != nil {
		c.reply("⚠️ No pude reiniciar solo: " + err.Error() + "\nReinicia el bot a mano.")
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
	exe, err := os.Executable()
	if err != nil {
		c.reply("❌ No pude localizar el ejecutable: " + err.Error())
		return
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}

	req, err := githubRequest("https://api.github.com/repos/" + githubRepo + "/releases/latest")
	if err != nil {
		c.reply("❌ " + err.Error())
		return
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		c.reply("❌ No pude consultar GitHub: " + err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.reply(fmt.Sprintf("❌ GitHub respondió HTTP %d. Si el repositorio es privado, define `GITHUB_TOKEN`.", resp.StatusCode))
		return
	}
	var rel ghRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&rel); err != nil {
		c.reply("❌ No pude leer la respuesta de GitHub: " + err.Error())
		return
	}
	tag := strings.TrimSpace(rel.TagName)
	if tag == "" {
		c.reply("⚠️ Todavía no hay ninguna versión publicada en GitHub.")
		return
	}
	if strings.TrimPrefix(tag, "v") == botVersion {
		c.reply(fmt.Sprintf("✅ Ya estás en la versión más reciente (v%s).", botVersion))
		return
	}

	want := releaseAssetName()
	assetURL := ""
	for _, a := range rel.Assets {
		if a.Name == want {
			assetURL = fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/%d", githubRepo, a.ID)
			break
		}
	}
	if assetURL == "" {
		c.reply(fmt.Sprintf("⚠️ La versión %s no tiene binario para *%s/%s*.\nCompílalo con Go o usa otro servidor.", tag, runtime.GOOS, runtime.GOARCH))
		return
	}

	c.reply("📥 Descargando " + tag + " (" + want + ")...")

	dlReq, err := githubRequest(assetURL)
	if err != nil {
		c.reply("❌ " + err.Error())
		return
	}
	dlReq.Header.Set("Accept", "application/octet-stream")

	resp, err = (&http.Client{Timeout: 10 * time.Minute}).Do(dlReq)
	if err != nil {
		c.reply("❌ No pude descargar el binario: " + err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.reply(fmt.Sprintf("❌ GitHub respondió HTTP %d al descargar el binario.", resp.StatusCode))
		return
	}

	tmp := exe + ".new"
	f, err := os.Create(tmp)
	if err != nil {
		c.reply("❌ No pude escribir junto al ejecutable: " + err.Error())
		return
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, 200<<20))
	closeErr := f.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil || n == 0 {
		_ = os.Remove(tmp)
		if copyErr == nil {
			copyErr = errors.New("la descarga quedó vacía")
		}
		c.reply("❌ Error al guardar el binario: " + copyErr.Error())
		return
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		_ = os.Remove(tmp)
		c.reply("❌ No pude dar permisos al binario: " + err.Error())
		return
	}
	if err := os.Rename(tmp, exe); err != nil {
		_ = os.Remove(tmp)
		c.reply("❌ No pude reemplazar el ejecutable: " + err.Error())
		return
	}

	c.reply(fmt.Sprintf("✅ Actualizado a %s.\n\n♻️ Reiniciando el bot...", tag))
	time.Sleep(500 * time.Millisecond)
	if err := restartSelf(exe); err != nil {
		c.reply("⚠️ No pude reiniciar solo: " + err.Error())
		return
	}
	os.Exit(0)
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

func (c *msgCtx) sendSticker(webp []byte) error {
	c.delayOnce()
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
	c.delayOnce()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	resp, err := c.client.Upload(ctx, png, whatsmeow.MediaImage)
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
		Mimetype:      proto.String("image/png"),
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

func (c *msgCtx) downloadMedia(video bool) {
	cmdName := "play"
	if video {
		cmdName = "video"
	}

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
		c.reply("Uso: " + c.app.findCommand(cmdName).usage)
		return
	}

	target, search, platform := resolveTarget(arg)
	if platform == "Kwai" {
		c.reply("⚠️ *Kwai* no está soportado: yt-dlp no tiene extractor para kwai.com.\nMándame un enlace de YouTube, TikTok o Facebook.")
		return
	}

	// TikTok se puede bajar en Go puro, así que en un hosting sin yt-dlp
	// igual funciona. Kwai y Pinterest tampoco lo necesitan.
	if platform == "TikTok" && video {
		if _, err := exec.LookPath(ytdlpPath); err != nil {
			c.tiktokDirectDownload(target)
			return
		}
	}

	bin, err := exec.LookPath(ytdlpPath)
	if err != nil {
		c.reply("❌ Falta *yt-dlp* para descargar de " + platform + ".\n\n*TikTok*, *Kwai* y *Pinterest* funcionan sin instalarlo. Para `.play` y `.video` de YouTube/Facebook necesitas yt-dlp en el servidor; si tu hosting no deja instalarlo, sube el binario `yt-dlp_linux` y define `YTDLP_PATH=./yt-dlp` (ver README).")
		return
	}

	select {
	case downloadSem <- struct{}{}:
		defer func() { <-downloadSem }()
	case <-time.After(20 * time.Second):
		c.reply("⏳ Hay descargas en curso, espera un momento e intenta de nuevo.")
		return
	}

	if search {
		c.reply(fmt.Sprintf("🔎 Buscando en YouTube: *%s*", clampText(arg, 120)))
	} else {
		c.reply(fmt.Sprintf("⬇️ Descargando de *%s*...", platform))
	}

	dir, err := os.MkdirTemp(downloadRoot(), "dl-")
	if err != nil {
		c.reply("❌ No pude crear la carpeta temporal: " + err.Error())
		return
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithTimeout(context.Background(), downloadTimeout)
	defer cancel()

	out, runErr := exec.CommandContext(ctx, bin, downloadArgs(target, video, height, dir)...).CombinedOutput()
	output := string(out)
	info := parseDownloadOutput(output)

	if info.path == "" {
		switch {
		case ctx.Err() != nil:
			c.reply("⏱️ La descarga pasó de 5 minutos y la cancelé. Prueba con algo más corto.")
		case isTooBig(output):
			c.reply("📦 Supera el límite de tamaño. Prueba con menos calidad, por ejemplo `.video enlace 360`.")
		case strings.Contains(strings.ToLower(output), "cookie"):
			c.reply("🔒 Ese contenido necesita cookies. Exporta un `cookies.txt` y define `YTDLP_COOKIES` con su ruta.")
		default:
			msg := "❌ No pude descargarlo."
			if tail := tailOutput(output, 600); tail != "" {
				msg += "\n" + codeBlock(tail, 700)
			} else if runErr != nil {
				msg += "\n" + runErr.Error()
			}
			c.reply(msg)
		}
		return
	}
	defer os.Remove(info.path)

	st, err := os.Stat(info.path)
	if err != nil {
		c.reply("❌ No encontré el archivo descargado: " + err.Error())
		return
	}

	if info.duration <= 0 {
		info.duration = probeDuration(info.path)
	}

	maxDur := maxAudioDur
	if video {
		maxDur = maxVideoDur
	}
	if info.duration > maxDur.Seconds() {
		c.reply(fmt.Sprintf("⏱️ Dura *%s* y el máximo es *%d minutos*. Prueba con algo más corto.",
			formatUptime(time.Duration(info.duration)*time.Second), int(maxDur.Minutes())))
		return
	}

	limit := int64(maxAudioSize)
	if video {
		limit = maxVideoSize
	}
	if st.Size() > limit {
		c.reply(fmt.Sprintf("📦 Pesa *%s* y el máximo es *%s*. Prueba con menos calidad o algo más corto.",
			humanBytes(st.Size()), humanBytes(limit)))
		return
	}

	data, err := os.ReadFile(info.path)
	if err != nil {
		c.reply("❌ No pude leer el archivo: " + err.Error())
		return
	}

	if video {
		err = c.sendVideoFile(data, info)
	} else {
		err = c.sendAudioFile(data, info)
	}
	if err != nil {
		c.reply("❌ No pude enviar el archivo: " + err.Error())
	}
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
	return err
}

// ─────────────────────────── Descargas: TikTok, Kwai y Pinterest ───────────────────────────

const browserUA = "Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Mobile Safari/537.36"

var (
	mediaHTTP    = &http.Client{Timeout: 90 * time.Second}
	errTooBig    = errors.New("archivo demasiado grande")
	pinImageRe   = regexp.MustCompile(`https://i\.pinimg\.com/(?:originals|\d+x)/([0-9a-f]{2})/([0-9a-f]{2})/([0-9a-f]{2})/([0-9a-f]{32})\.(jpg|jpeg|png|webp|gif)"`)
	pinVideoRe   = regexp.MustCompile(`https://v1\.pinimg\.com/videos/[^"\\\s]+?\.mp4`)
	pinAnyRe     = regexp.MustCompile(`https://i\.pinimg\.com/(?:originals|\d+x)/([0-9a-f]{2})/([0-9a-f]{2})/([0-9a-f]{2})/([0-9a-f]{32})\.(jpg|jpeg|png|webp|gif)`)
	kwaiMp4Re    = regexp.MustCompile(`https://[^"\\\s]+?\.mp4[^"\\\s]*`)
	tiktokPlayRe = regexp.MustCompile(`"playAddr":"([^"]+)"`)
	tiktokDescRe = regexp.MustCompile(`"desc":"((?:[^"\\]|\\.)*)"`)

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

func imageSize(data []byte) (uint32, uint32) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0
	}
	return uint32(cfg.Width), uint32(cfg.Height)
}

// ── Álbum de WhatsApp ──

func (c *msgCtx) sendMediaItem(it mediaItem) error {
	c.delayOnce()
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

	c.delayOnce()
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
		time.Sleep(450 * time.Millisecond)
	}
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

	select {
	case downloadSem <- struct{}{}:
		defer func() { <-downloadSem }()
	case <-time.After(20 * time.Second):
		c.reply("⏳ Hay descargas en curso, espera un momento e intenta de nuevo.")
		return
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

	data, err := fetchBytes(src, maxVideoSize)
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

// tiktokVideoURL saca el playAddr del JSON que TikTok incrusta en la página.
func tiktokVideoURL(page string) string {
	m := tiktokPlayRe.FindStringSubmatch(page)
	if len(m) != 2 {
		return ""
	}
	u := decodeJSString(m[1])
	if strings.HasPrefix(u, "http") {
		return u
	}
	return ""
}

// tiktokCaption saca la descripción del video (el <title> es genérico).
func tiktokCaption(page string) string {
	m := tiktokDescRe.FindStringSubmatch(page)
	if len(m) != 2 {
		return ""
	}
	s := decodeJSString(m[1])
	if unq, err := strconv.Unquote(`"` + s + `"`); err == nil {
		s = unq
	}
	return strings.TrimSpace(s)
}

// decodeJSString deshace los escapes que TikTok mete en el JSON embebido.
func decodeJSString(s string) string {
	return strings.NewReplacer(
		`\u002F`, "/", `\u002f`, "/",
		`\u0026`, "&", `\u003D`, "=", `\u003F`, "?",
		`\/`, "/", "&amp;", "&",
	).Replace(s)
}

// tiktokDirect baja el video sin yt-dlp: pide la página con cookies (TikTok
// firma el CDN contra la sesión) y luego el MP4 con Referer.
func tiktokDirect(link string) ([]byte, string, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, "", err
	}
	cl := &http.Client{Timeout: 2 * time.Minute, Jar: jar}

	req, err := http.NewRequest(http.MethodGet, link, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept-Language", "es-ES,es;q=0.9,en;q=0.8")
	resp, err := cl.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("la página respondió HTTP %d", resp.StatusCode)
	}
	page, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, "", err
	}

	src := tiktokVideoURL(string(page))
	if src == "" {
		return nil, "", errors.New("no encontré el video en la página (privado, eliminado o bloqueado en tu región)")
	}

	req2, err := http.NewRequest(http.MethodGet, src, nil)
	if err != nil {
		return nil, "", err
	}
	req2.Header.Set("User-Agent", browserUA)
	req2.Header.Set("Referer", "https://www.tiktok.com/")
	resp2, err := cl.Do(req2)
	if err != nil {
		return nil, "", err
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK && resp2.StatusCode != http.StatusPartialContent {
		return nil, "", fmt.Errorf("el CDN respondió HTTP %d", resp2.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp2.Body, maxVideoSize+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > maxVideoSize {
		return nil, "", errTooBig
	}
	if len(data) < 1024 {
		return nil, "", errors.New("el archivo vino vacío")
	}
	return data, tiktokCaption(string(page)), nil
}

func (c *msgCtx) tiktokDirectDownload(link string) {
	select {
	case downloadSem <- struct{}{}:
		defer func() { <-downloadSem }()
	case <-time.After(20 * time.Second):
		c.reply("⏳ Hay descargas en curso, espera un momento e intenta de nuevo.")
		return
	}

	c.reply("⬇️ Descargando de *TikTok*...")
	data, caption, err := tiktokDirect(link)
	if err != nil {
		if errors.Is(err, errTooBig) {
			c.reply("📦 El video supera el límite de *50 MB*.")
		} else {
			c.reply("❌ No pude descargar el video: " + err.Error())
		}
		return
	}
	if err := c.sendMediaItems([]mediaItem{{data: data, video: true, mime: "video/mp4"}}, clampText(caption, 200)); err != nil {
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

	select {
	case downloadSem <- struct{}{}:
		defer func() { <-downloadSem }()
	case <-time.After(20 * time.Second):
		c.reply("⏳ Hay descargas en curso, espera un momento e intenta de nuevo.")
		return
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
			if data, err := fetchBytes(best, maxVideoSize); err == nil {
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
		data, err := fetchBytes(u, maxAudioSize)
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

	urls, apiErr := pinterestSearchAPI(q)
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

	select {
	case downloadSem <- struct{}{}:
		defer func() { <-downloadSem }()
	case <-time.After(20 * time.Second):
		c.reply("⏳ Hay descargas en curso, espera un momento e intenta de nuevo.")
		return
	}

	var items []mediaItem
	for _, u := range urls {
		data, err := fetchBytes(pinterestOrig(u), maxAudioSize)
		if err != nil {
			if data, err = fetchBytes(u, maxAudioSize); err != nil {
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

// downloadArgs arma la invocación de yt-dlp. Es pura para poder probarla.
func downloadArgs(target string, video bool, height int, dir string) []string {
	args := []string{
		"--no-playlist", "--no-progress", "--restrict-filenames",
		"--socket-timeout", "15", "--retries", "3",
		"-o", filepath.Join(dir, "%(id)s.%(ext)s"),
		"--print", "after_move:FILE:%(filepath)s",
		"--print", "after_move:DUR:%(duration)s",
		"--print", "after_move:TITLE:%(title)s",
	}
	if ytdlpCookies != "" {
		if _, err := os.Stat(ytdlpCookies); err == nil {
			args = append(args, "--cookies", ytdlpCookies)
		}
	}
	if video {
		args = append(args,
			"-f", fmt.Sprintf("bv*[height<=%d]+ba/b[height<=%d]/b", height, height),
			"--merge-output-format", "mp4",
			"--max-filesize", "50M",
		)
	} else {
		args = append(args,
			"-x", "--audio-format", "mp3", "--audio-quality", "128K",
			"--embed-metadata",
			"--max-filesize", "24M",
		)
	}
	return append(args, target)
}

func parseDownloadOutput(out string) dlInfo {
	var info dlInfo
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "FILE:"):
			info.path = strings.TrimSpace(strings.TrimPrefix(line, "FILE:"))
		case strings.HasPrefix(line, "DUR:"):
			if f, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, "DUR:")), 64); err == nil {
				info.duration = f
			}
		case strings.HasPrefix(line, "TITLE:"):
			info.title = strings.TrimSpace(strings.TrimPrefix(line, "TITLE:"))
		}
	}
	return info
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

func isTooBig(out string) bool {
	l := strings.ToLower(out)
	return strings.Contains(l, "max-filesize") || strings.Contains(l, "larger than") || strings.Contains(l, "file is larger")
}

// probeDuration saca la duración con ffprobe (viene con ffmpeg) si yt-dlp no la dio.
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

// cleanOldDownloads borra restos de descargas interrumpidas (más de 3 h).
func cleanOldDownloads() {
	entries, err := os.ReadDir(downloadRoot())
	if err != nil {
		return
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		if time.Since(info.ModTime()) > 3*time.Hour {
			_ = os.RemoveAll(filepath.Join(downloadRoot(), e.Name()))
		}
	}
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

	c.delayOnce()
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
		c.reply("🤖 La IA no está configurada.\n\nDefine `AI_API_KEY` (y opcionalmente `AI_BASE_URL`, `AI_MODEL`) y reinicia el bot.")
		return
	}
	if !aiModelAllowed() {
		c.reply("⚠️ El modelo configurado no está permitido. Revisa `AI_MODEL` y `AI_MODELS`.")
		return
	}

	used, ok := c.app.aiTake(c.userKey)
	if !ok {
		c.reply(fmt.Sprintf("⏳ Llegaste al límite de *%d* usos de IA por hoy. Vuelve mañana.", aiDailyLimit))
		return
	}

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
	c.reply(fmt.Sprintf("%s\n\n_🤖 %s · %d/%d usos hoy_", answer, aiModel, used, aiDailyLimit))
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

func (c *msgCtx) delayOnce() {
	if c.delayed {
		return
	}
	c.delayed = true
	if c.chat.Server != types.GroupServer && c.chat.Server != types.DefaultUserServer {
		return
	}
	presence(c.client, c.chat, types.ChatPresenceComposing)
	time.Sleep(randomReplyDelay())
	presence(c.client, c.chat, types.ChatPresencePaused)
}

func (c *msgCtx) sendText(text string) {
	c.delayOnce()
	if _, err := sendText(c.client, c.chat, clampText(text, 6000)); err != nil {
		fmt.Printf("⚠️  No se pudo enviar respuesta a %s: %v\n", c.chat, err)
	}
}

func (c *msgCtx) sendMention(text string, mentions []string) {
	c.delayOnce()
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

func presence(client *whatsmeow.Client, chat types.JID, state types.ChatPresence) {
	if !client.IsConnected() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = client.SendChatPresence(ctx, chat, state, types.ChatPresenceMediaText)
}

func randomReplyDelay() time.Duration {
	spread := int64(maxReplyDelay-minReplyDelay) + 1
	return minReplyDelay + time.Duration(rand.Int64N(spread))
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
