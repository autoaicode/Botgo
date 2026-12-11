# 🦈 GuraBot — bot de WhatsApp en un solo archivo (Go)

Bot de WhatsApp con [whatsmeow](https://github.com/tulir/whatsmeow). Todo el bot vive en
`main.go`: vinculación por **código de 8 dígitos** y comandos con `switch`.

## Requisitos

- Go 1.26 o superior (`go version`) **solo si vas a compilar**. También puedes usar el binario ya
  compilado de [Releases](https://github.com/autoaicode/Botgo/releases/latest) y no instalar nada.
- No hace falta gcc: la sesión usa SQLite puro en Go (`modernc.org/sqlite`)
- Funciona en Windows, Linux, macOS y **Termux (Android)**

## Instalar y ejecutar

```bash
go mod tidy
PHONE=5215512345678 go run .
```

Al arrancar sin sesión, el bot **pregunta el número por consola** (con código de país, solo dígitos,
sin `+`, sin espacios, sin `0` inicial). También puedes pasarlo con `PHONE=5215512345678 go run .`
para no escribirlo.

Después aparece el **código de vinculación** (formato `ABCD-1234`, 8 caracteres).
En el teléfono: **WhatsApp → Ajustes → Dispositivos vinculados → Vincular un dispositivo →
Vincular con número de teléfono** y escribe el código. Caduca en ~160 s.

La sesión se guarda en la carpeta **`sessions/`** (archivo `sessions/botgo.db`); en los siguientes
arranques ya no pregunta nada: reconecta solo desde ahí. Si quieres desvincular, borra la carpeta
`sessions/`.

## Hosting gratis (sin instalar dependencias)

Los hostings de bots gratis suelen dar Node.js o Python, pero **no Go, `pip` ni `apt`**, así que
`go build`, `go mod tidy` y `pip install …` fallan. La solución es no compilar ni instalar nada
en el servidor: se sube el **binario estático** (Go puro, sin cgo, con todo dentro) y se ejecuta.

1. Descarga el binario de tu arquitectura desde
   [Releases](https://github.com/autoaicode/Botgo/releases/latest):
   `botgo-linux-amd64` (hosting/VPS x86_64) o `botgo-linux-arm64` (ARM64).
2. Súbelo a la carpeta del servidor y dale permisos:

   ```bash
   chmod +x botgo-linux-amd64
   ./botgo-linux-amd64
   ```

3. En el panel del hosting pon como comando de inicio `./botgo-linux-amd64` (o renómbralo a
   `botgo` y usa `./botgo`).
4. Define `PHONE` y `OWNER_NUMBER` en las variables de entorno del panel. En el primer arranque
   mira la consola para vincular con el código de 8 dígitos.

Notas para hostings gratis:

- El binario ya incluye whatsmeow y SQLite: **no** necesita `go`, `git`, `gcc`, `python` ni `npm`.
- La carpeta `sessions/` debe ser **persistente**. Si el hosting borra el disco en cada reinicio,
  tendrás que vincular el bot otra vez en cada arranque.
- `.update` detecta que no hay Go y descarga solo el binario de la última release (el ejecutable
  debe estar en una carpeta con permiso de escritura). Si el repositorio es privado, define
  `GITHUB_TOKEN` con un token de solo lectura y permiso **Contents: Read**; si es público no hace
  falta. Sin ese permiso GitHub responde 404 aunque las releases existan.
- `.tiktok`, `.kwai`, `.pinterest`, `.play` y `.video`/`.play2` funcionan **sin instalar nada**:
  descargan con APIs (YouTube por YOSOYYO/TubeAPI, TikTok por tikwm, Facebook e Instagram por
  YOSOYYO), así que no necesitan `yt-dlp` ni `ffmpeg`.
- Consumo aproximado: **80–150 MB de RAM**. Con 256 MB puede quedarse corto al subir videos;
  512 MB va bien.

Para publicar una versión nueva y que aparezcan los binarios basta con cambiar `botVersion`, hacer
commit y subir a `main`: GitHub Actions compila Linux amd64/arm64/armv7 y Windows y actualiza la
release `v<versión>` con los binarios (también se puede forzar subiendo un tag `v1.5.0`).

## Termux (Android)

Compatible de fábrica: no usa cgo ni compiladores del sistema, así que compila y corre en Termux
sin gcc. Comandos de instalación completos, de cero:

```bash
pkg update -y && pkg upgrade -y
pkg install -y golang git

git clone https://github.com/autoaicode/Botgo.git
cd Botgo

go build -ldflags "-s -w" -o botgo .
./botgo
```

Comprueba la versión de Go antes de compilar (`go version`): debe ser **1.26 o superior**. Si es
más vieja, actualiza Termux con `pkg upgrade`.

Al ejecutarlo pregunta el número en consola y muestra el código de 8 dígitos, igual que en PC.
La sesión queda en `sessions/botgo.db` y en los siguientes arranques reconecta sola:

```bash
./botgo
```

### Dejarlo encendido en segundo plano

Android duerme las apps para ahorrar batería, así que usa wake-lock y un proceso desacoplado:

```bash
termux-wake-lock
nohup ./botgo > botgo.log 2>&1 &
tail -f botgo.log          # ver la salida; Ctrl+C no detiene el bot
```

Para detenerlo: `pkill -x botgo` (`pkill -f` también funciona, pero puede cerrar la propia terminal).
Alternativa con tmux:

```bash
pkg install -y tmux
tmux new -s bot
./botgo                    # Ctrl+B luego D para salir sin cerrarlo
tmux attach -t bot                # volver a entrar
```

También desactiva la optimización de batería para Termux en los ajustes de Android.

### Descargas en Termux (sin instalar nada)

`.play`, `.video`/`.play2`, `.tiktok`, `.kwai` y `.pinterest` usan APIs o Go puro, así que no hay
que instalar `yt-dlp`, `ffmpeg`, Python ni Deno. El audio de `.play` solo está disponible para
YouTube; para TikTok, Facebook e Instagram usa `.play2 <enlace>` (video).

### Actualización automática

Al arrancar (a los 90 segundos) y después cada `UPDATE_INTERVAL` horas (6 por defecto) el bot
consulta la última release de GitHub. Si es más nueva que la compilada, descarga el binario de su
sistema (`botgo-linux-amd64`, `botgo-linux-arm64`, …), lo reemplaza, avisa al dueño por WhatsApp y
se reinicia solo. No necesita Go, git ni permisos especiales: sirve igual en Termux y en hostings
gratuitos donde no se puede instalar nada.

- `AUTO_UPDATE=off` lo desactiva (entonces solo queda `.update` a mano).
- `UPDATE_INTERVAL=12` cambia la frecuencia, en horas.
- `OWNER_NUMBER` recibe el aviso de actualización; sin él se actualiza en silencio.
- Los errores (sin internet, repo privado sin `GITHUB_TOKEN`, binario del sistema no publicado) van
  al log y solo se avisan al dueño cuando el mensaje cambia, para no spamear.
- Con `go run` no puede reemplazarse a sí mismo (el ejecutable es temporal); compila con
  `go build -o botgo .`. Si ya está en la última versión no hace nada.
- `.version` (`.ver`) muestra la versión, la plataforma, la última comprobación y si hay una nueva.
- En la consola (con `CONSOLE_ANIM` activo) la actualización tiene su propia animación: el título
  muestra la versión nueva, una barra avanza con el porcentaje real de la descarga y el tiburón
  nada mientras cambia la etapa (descarga, instalación, reinicio). Con la animación apagada se
  imprime el porcentaje en una sola línea.

#### `.rich`: mensajes especiales de WhatsApp

`#rich` sin argumentos lista los 13 tipos disponibles y `#rich <número|nombre>` manda uno de
ejemplo, con el protobuf real de WhatsApp:

| # | Nombre | Qué manda |
|---|--------|-----------|
| 1 | formatos | negrita, cursiva, tachado, mono, cita y listas en un texto normal |
| 2 | vista | texto extendido con vista previa propia (título y descripción) |
| 3 | botones | `InteractiveMessage` con botones `cta_url`, `cta_copy` y `cta_call` |
| 4 | lista | `InteractiveMessage` con `single_select` (menú desplegable) |
| 5 | interactivo | `InteractiveMessage` + `NativeFlow` con botones `quick_reply` |
| 6 | carrusel | `InteractiveMessage` con varias tarjetas deslizables, cada una con su miniatura subida como imagen |
| 7 | plantilla | `TemplateMessage` con título, contenido, pie y botón |
| 8 | encuesta | `PollCreationMessage` con tres opciones |
| 9 | evento | `EventMessage` con fecha, recordatorio e invitados |
| 10 | airich | `AIRichResponseMessage` con submessages (texto, código, tabla y LaTeX) y `unifiedResponse` en base64 |
| 11 | a2ui | `richResponse` con submessages y view models GenAI (A2UI) en el `unifiedResponse` base64 |
| 12 | contacto | `ContactMessage` con la tarjeta vCard del bot |
| 13 | ubicacion | `LocationMessage` con nombre, dirección y enlace al mapa |

Los tipos 3, 4, 5 y 6 se mandan como lo hace WhatsApp Web: además del protobuf, el stanza lleva
los nodos `<biz>` y `<interactive type="native_flow"><native_flow v="9" name="mixed"/>` que
usa Baileys; sin ellos el servidor contesta `405` o `479`. AI rich y A2UI (10 y 11) van dentro
de `botForwardedMessage` con la metadata de bot y el JSON del `unifiedResponse` en base64, igual
que Meta AI. La plantilla (7) sigue siendo exclusiva de la API de WhatsApp Business. Si tu
cuenta o tu versión del cliente rechaza un tipo, `.rich` manda el mismo contenido en texto en
vez de dejar el error; la encuesta, el evento, el contacto y la ubicación también tienen ese
respaldo. En una cuenta Business los mensajes reales se envían igual.

#### `.hora`: reloj en una imagen

`#hora` manda una **tarjeta PNG** que el bot dibuja al vuelo (1200×760, dibujada al doble y
reducida para que los bordes queden suaves): el título, el anillo de segundos, la hora grande, el
lugar, la fecha larga en español y la zona con el desfase UTC. Va como foto con un pie corto
(`🕐 *Bogotá* · 15:04:05` y la fecha), así que se ve igual en Android, iPhone, Web y Desktop.

- `#hora` usa la zona del dispositivo (`auto`).
- `#hora japon`, `#hora cdmx`, `#hora buenos aires`… usan el mapa país/ciudad, con coincidencia
exacta y parcial y sin distinguir mayúsculas; el nombre se muestra bien escrito (*Bogotá*,
*Ciudad de México*, *Buenos Aires*), no solo con la primera letra en mayúscula.
- La tarjeta usa las fuentes Go embebidas en el binario (`golang.org/x/image/font/gofont`), sin
archivos externos ni cgo; el anillo marca los segundos del instante en que se generó.
- Si dibujar o subir la imagen falla, el bot manda el mismo reloj en texto (hora, fecha y desfase
UTC), para que el comando nunca quede sin respuesta.
- La pantalla HTML con `embedded_screens` que se probó antes quedó fuera: WhatsApp la mostraba
como texto plano más una burbuja rica vacía. Una imagen se dibuja en todos los clientes.

Alias: `.time`, `.reloj`, `.clock`.

#### `.device`: de qué dispositivo viene el mensaje

`#device` (o `#device` respondiendo a un mensaje) muestra lo que WhatsApp sí expone:

- El **prefijo del ID**, la pista que usan los bots: `3EB0` = WhatsApp Web/Desktop o app
  vinculada, `BAE5` = móvil, `3A` = iPhone y un ID numérico = cliente con puente de
  Facebook/Android.
- El **tipo de cifrado** del chat: sesión Signal 1:1, `Sender Key` de grupo (cifrado de grupo),
  difusión (una copia 1:1 por destinatario) o canal (sin extremo a extremo).
- El **modo de direccionamiento**: `PN` (número de teléfono) o `LID` (identidad oculta de las
  cuentas nuevas), más la identidad alterna si existe.
- Metadatos: si se envió desde otro dispositivo tuyo (`phash`), tipo de mensaje, media, hora y
  nombre.

WhatsApp no manda la plataforma en el protocolo, así que el dispositivo es una deducción (el
prefijo puede fallar en mensajes antiguos, editados o reenviados), no un dato exacto.

### Errores: cada fallo queda en el repositorio

Los fallos reales del bot (comandos que revientan, `panic` de un mensaje) se apuntan siempre en
`sessions/errores.log`. Si `GITHUB_TOKEN` tiene permiso **Contents: Read and write**, además se
suben a [`errores/ultimos.md`](https://github.com/autoaicode/Botgo/blob/main/errores/ultimos.md) en
la rama `main`, con fecha y origen de cada uno, y se quedan los últimos `ERROR_REPORT_MAX` (40).
Así se pueden revisar y arreglar desde GitHub sin mirar la consola del teléfono.

- Antes de publicar se ocultan los teléfonos y las claves que aparezcan en el mensaje.
- El mismo error no se repite durante 6 horas, y el archivo se reescribe como mucho cada
  `ERROR_REPORT_MIN` minutos (10 por defecto).
- Sin token, o con `ERROR_REPORT=off`, no se toca el repositorio: todo queda en `sessions/errores.log`.

### Actualizar en Termux

Desde WhatsApp con `.update` (hace `git pull`, recompila y se reinicia solo) o a mano:

```bash
cd Botgo && git pull --ff-only && go build -ldflags "-s -w" -o botgo . && pkill -x botgo && nohup ./botgo > botgo.log 2>&1 &
```

Notas de Termux:

- Recomendado un dispositivo de **64 bits (arm64)**: compila sin cgo. En 32 bits el enlazador de
  Go exige cgo, así que instala también `pkg install -y clang`.
- Compilar `modernc.org/sqlite` en el teléfono tarda y consume RAM. Si el build se cae por memoria:
  `go build -p 1 -ldflags "-s -w" -o botgo .`.
- El binario `botgo` y la carpeta `sessions/` deben quedarse en la misma carpeta donde ejecutas el
  bot (`.update` compila y se reinicia ahí mismo).

## Comandos

Cada mensaje se atiende en su propia goroutine y la respuesta sale **de una**: sin retraso
humano, sin cola, sin *cooldown* y sin límite de comandos en paralelo. Los avisos de progreso de
`.update` también salen al instante.

Prefijos válidos: `#` `/` `!` (los únicos que acepta el bot). El prefijo puede ir pegado
o separado del comando: `#ping` y `# ping` funcionan igual.

### General

| Comando | Qué hace |
|---------|----------|
| `.menu` | Menú completo con imagen (temática Gawr Gura) en un solo mensaje: la foto lleva el menú como pie de foto, sin páginas |
| `.help <comando>` | Descripción, uso, alias y permisos |
| `.ping` | Latencia de envío, uptime, versión y estado |
| `.version` (`.ver`) | Versión, plataforma, uptime y estado de las actualizaciones |
| `.update` | Con Go: `git pull` y recompila. Sin Go (hosting): baja el binario de la última release y reinicia (solo dueño si hay `OWNER_NUMBER`) |
| `.rich [1-13|nombre]` | Manda mensajes especiales de WhatsApp: formatos, vista previa, botones, listas, interactivo, carrusel, plantilla, encuesta, evento, AI rich, A2UI, contacto y ubicación |
| `.device` | Deduce el dispositivo y el tipo de cifrado del mensaje (o del citado) por el prefijo del ID, PN/LID y el cifrado del chat |

### Multimedia y utilidades

| Comando | Qué hace |
|---------|----------|
| `.sticker` | Imagen → sticker WebP 512×512 (responde a una imagen o mándala con el texto `.sticker`) |
| `.toimg` | Sticker WebP → imagen PNG (responde al sticker) |
| `.qr <texto>` | Genera un código QR como imagen |
| `.clima <ciudad>` | Clima actual vía Open-Meteo (sin API key) |
| `.hora [país/ciudad]` | Tarjeta con la hora, la fecha y la zona en una imagen; sin argumento usa tu zona y con país o ciudad (`.hora japon`) la de ese lugar |
| `.encuesta pregunta \| op1 \| op2` | Crea una encuesta nativa de WhatsApp |
| `.acortar <url>` | Acorta un enlace con is.gd |

Los stickers usan el encoder WebP en Go puro, sin ffmpeg. En videos se usa la miniatura que
WhatsApp incluye en el mensaje, así que la calidad es baja (no se decodifica video en el teléfono).
Solo se pueden convertir imágenes que el bot haya recibido desde que está encendido.

### Descargas (`.play`, `.video`, `.tiktok`, `.kwai` y `.pinterest`)

| Comando | Qué hace |
|---------|----------|
| `.play <texto o enlace>` | Audio MP3 128 kbps (si escribes texto, busca el primero en YouTube) |
| `.video <enlace> [360\|480\|720]` · `.play2` | Video MP4 por API, 480p por defecto y 720p como máximo |
| `.shorts <enlace>` | YouTube Short en MP4 (720p) |
| `.ytsearch <búsqueda>` | Busca videos en YouTube y lista hasta 8 con enlace |
| `.tiktok <enlace o texto>` | Video de TikTok sin watermark vía tikwm (con texto busca y manda hasta 3 en álbum) |
| `.kwai <enlace>` | Video de Kwai sin marca de agua (scraping del `contentUrl`) |
| `.pinterest <enlace o texto>` | Pin o tablero como álbum; con texto busca (API de YOSOYYO, buscador de Pinterest y `r.jina.ai`) |

`.play` y `.play2` (alias de `.video`) usan **solo APIs**, sin `yt-dlp` ni binarios externos.
Para YouTube el proveedor primario es la **API de Gura**: si escribes texto busca con
`/search/youtube` y baja el **primer resultado**; el audio sale de `/download/ytmp3` y el video de
`/download/ytmp4` (que devuelve los formatos disponibles y el bot elige el más alto que no pase de
la altura pedida). Si esa API falla, el bot sigue con YOSOYYO y, al final, TubeAPI. TikTok va por
tikwm, y Facebook e Instagram por YOSOYYO. La plataforma se detecta por el enlace. El audio por API
solo existe para YouTube: con un enlace de TikTok, Facebook o Instagram usa `.play2` para bajar el
video.

Antes del archivo, `.play` y `.play2` mandan una **tarjeta con la portada** (fondo, miniatura,
formato `AUDIO · MP3` o `VIDEO · MP4 480p`, título, canal y duración) y reaccionan al mensaje con
**⏳ mientras descargan** y con **🎧 / 🎬 al terminar** (o ❌ si algo falla). Si la portada no se
puede bajar, cae a la imagen con el pie de siempre y, si tampoco, al texto.

Cada descarga tiene su **barra de progreso en la consola**: empieza con `📥 Empezando descarga:
<nombre>`, avanza en tiempo real con los bytes reales (porcentaje, MB y velocidad) y termina en
**100 % ✅** justo antes de enviar el archivo al chat. Con la animación activa la barra se pinta
dentro del marco (`📥 descargas en curso`); si la consola está redirigida a un archivo, el bot
edita una sola línea en el sitio. Dos descargas a la vez se ven como dos barras.

**Kwai no tiene API de descarga**, por eso `.kwai` lee la página del video y baja el MP4 del `contentUrl`
del JSON-LD (acepta `kwai.com/@usuario/video/<id>`, `k.kwai.com/...` y enlaces cortos que redirijan
ahí). Si el video es privado o de otra región, avisa.

`.pinterest` acepta el enlace de un **pin** (manda el video si es un video pin o la imagen), de un
**tablero** (`pinterest.com/usuario/tablero/`) o de un **perfil**, y lo envía como **álbum** de hasta
10 imágenes. Si le pasas texto (por ejemplo `.pinterest gatos`), busca y manda los resultados en
álbum con tres rutas en cascada:

1. La API de YOSOYYO (`/api/pinterest`), que es la más rápida.
2. El buscador interno de Pinterest (`BaseSearchResource`).
3. Si responde **403** (típico desde servidores), renderiza la misma página de búsqueda con
   `https://r.jina.ai/` y saca las imágenes de `i.pinimg.com` (se piden en tamaño `originals`).

Si ambas fallan, avisa y sugiere mandar el enlace del pin o del tablero. El respaldo usa un servicio
externo de render (`r.jina.ai`), así que la búsqueda por texto depende de que esté disponible.

Los álbumes se arman con un `AlbumMessage` y luego cada imagen/video con su `MessageAssociation`
(`MEDIA_ALBUM`), que es lo que WhatsApp muestra como un solo grupo de fotos.

Límites pensados para un teléfono: audio de hasta **15 min / 16 MB**, video de hasta **15 min / 50 MB**
(`maxAudioDur`, `maxVideoDur`, `maxAudioSize`, `maxVideoSize`), 2 descargas simultáneas como máximo y
corte automático a los 5 minutos. Cada descarga usa una carpeta temporal propia que se borra al
terminar, y al arrancar se limpian los restos de más de 3 horas.

### Descargas con APIs gratis (sin instalar nada)

Estos comandos son un port de los métodos de
[Bot.python](https://github.com/Andresv27728/Bot.python) (el bot de Telegram del mismo autor) y usan
claves públicas gratuitas, así que funcionan en un hosting donde no se puede instalar `pip`, `apt`
ni binarios externos.

| Comando | Qué hace |
|---------|----------|
| `.instagram <enlace>` | Foto o video de un post de Instagram (hasta 4 medios en álbum) |
| `.facebook <enlace>` | Video de Facebook o reel en HD/SD (lee la página pública y usa la API solo si falla) |
| `.fbstalk <enlace>` | Info de un video o perfil de Facebook |
| `.spotify <búsqueda>` | Busca canciones en Spotify con duración y enlace |
| `.spotifydl <enlace>` | Baja una canción de Spotify como audio |
| `.mediafire <enlace>` | Archivo de MediaFire (lee la página y baja el enlace directo) |
| `.captura <url>` | Captura de pantalla de una web |
| `.curl <url>` | Código de estado, tipo de contenido y vista previa del cuerpo de una URL |
| `.tourl <url>` | Sube un archivo a servidores públicos y devuelve los enlaces |
| `.ytmusic <búsqueda>` | Busca música en YouTube Music |

`.play`, `.play2` (`.video`) y `.shorts` de YouTube funcionan **solo con APIs**: primero la API de
Gura (`/search/youtube`, `/download/ytmp3` y `/download/ytmp4`) y, si esa ruta falla,
`YOSOYYO /api/youtube/v2` y al final **TubeAPI**. No hace falta instalar nada, ni en Termux ni en un
hosting gratis. `.ytsearch` usa `/api/ytsearch` para buscar y devuelve títulos, canal, duración y
enlace de cada video.

TikTok usa **tikwm.com**, que devuelve el MP4 sin marca de agua y también permite buscar por texto.
Es la única ruta (API), sin scraping ni binarios externos.

### IA

| Comando | Qué hace |
|---------|----------|
| `.ai <pregunta>` | Modelo OpenAI-compatible si hay `AI_API_KEY`; si no, DeepSeek gratis |
| `.deepseek <pregunta>` | IA DeepSeek de la API de YOSOYYO (gratis) |
| `.deepai <pregunta>` | Chat de DeepAI (`deepai.org/chat`) |
| `.humanizar [estilo] <texto>` | Reescribe un texto con HumanizeAI (estilos: informal, formal, académico…) |
| `.tts <texto>` | Convierte un texto en nota de voz |
| `.brat <texto>` / `.bratvid <texto>` | Imagen o video con el estilo brat |
| `.banner <texto>` | Banner de bienvenida |
| `.cumple <nombre> <edad> <fecha>` | Tarjeta de cumpleaños |
| `.nivel <nombre> <nivel> <xp> <máx>` | Tarjeta de nivel |
| `.apistatus` | Consumo diario de la API de YOSOYYO |

Con `AI_API_KEY` funciona cualquier API compatible con OpenAI cambiando `AI_BASE_URL` y `AI_MODEL`.
Sin clave, `.ai` cae en DeepSeek gratis. No hay cupo diario: cada `.ai` suma un uso y nada más,
y los modelos permitidos se limitan con `AI_MODELS`.

### Consultas y datos

Todas usan APIs públicas gratuitas (ninguna necesita clave):

| Comando | Qué hace |
|---------|----------|
| `.wiki <tema>` | Resumen de Wikipedia en español |
| `.traducir <idioma> <texto>` | Traduce con MyMemory (también `.traducir es>en texto`) |
| `.noticias` | Titulares de BBC Mundo y El País (RSS) |
| `.cripto <moneda>` | Precio en USD/EUR y variación 24 h (CoinGecko) |
| `.divisa <cantidad> <de> <a>` | Convierte divisas (ej. `.divisa 100 USD EUR`) |
| `.sismos` | Sismos de magnitud 2.5+ en las últimas 24 h (USGS) |
| `.pokemon <nombre>` | Ficha con tipos, stats e imagen (PokeAPI) |
| `.github <usuario>` | Perfil y repos recientes de GitHub |
| `.ip <ip o dominio>` | Geolocalización (ip-api) |
| `.dns <dominio> [tipo]` | Consulta DNS por Google (A, MX, TXT…) |
| `.whois <dominio>` | Registro y caducidad vía RDAP |
| `.nasa [tema]` | Foto astronómica del día o imágenes de la NASA |
| `.receta [plato]` / `.trago [nombre]` | Receta o cóctel con ingredientes (TheMealDB/TheCocktailDB) |
| `.serie <título>` | Serie con sinopsis (TVMaze) |
| `.anime <título>` | Anime con portada y sinopsis (AniList) |
| `.libro <título>` | Libro y portada (Open Library) |
| `.aire <ciudad>` | Calidad del aire (Open-Meteo) |
| `.pais <nombre>` | Capital, moneda y resumen del país |
| `.stack <búsqueda>` | Preguntas de Stack Overflow |
| `.radio <nombre>` | Emisoras de radio en línea |
| `.mc <servidor>` | Estado de un servidor de Minecraft |
| `.trivia` | Pregunta de trivia con opciones |
| `.wayback <url>` | Copia más antigua en Internet Archive |
| `.sol <ciudad>` | Amanecer, atardecer y duración del día |
| `.accion <símbolo>` | Cotización (Twelve Data, clave `demo`) |
| `.iss` | Posición de la Estación Espacial Internacional |
| `.color <hex>` | Datos de un color |
| `.nombre <nombre>` | Edad, género y país probables |
| `.feriados <código> [año]` | Feriados oficiales (ej. `.feriados CO`) |
| `.producto <código>` | Info nutricional (Open Food Facts) |
| `.musica <artista>` / `.letra <canción o artista>` | MusicBrainz y letras (LRCLIB primero, luego Musixmatch, lyrics.ovh y YOSOYYO) |
| `.lrc <artista> - <canción>` | Letra sincronizada por Musixmatch, enviada como archivo `.lrc` |
| `.bili <búsqueda>` | Busca videos en Bilibili (título, autor, duración y enlace) |
| `.bilitop` | Animes en tendencia de Bilibili |
| `.komik <búsqueda>` / `.komik ultimos` / `.komik info <slug>` | Cómics en Komikcast (portada, sinopsis y capítulos) |
| `.deporte <equipo>` | Ficha de equipo (TheSportsDB) |
| `.covid [país]` | Datos de COVID-19 |
| `.app <búsqueda>` / `.universidad <país>` | App Store y universidades |
| `.mar <ciudad>` / `.f1` | Oleaje y última carrera de F1 |
| `.publicar [título \|] <texto>` | Publica un texto largo en telegra.ph |
| `.claves` | Qué claves usa el bot y cuáles son gratis |
| `.buscar <texto>` | Encuentra un comando por nombre o tema |
| `.info` / `.salud` | Tus datos de WhatsApp / estado del bot |
| `.dispositivo` | Datos del teléfono: modelo, Android, procesador, RAM, almacenamiento, batería y temperatura |

### Diversión

| Comando | Qué hace |
|---------|----------|
| `.perro` / `.gato` / `.zorro` | Foto aleatoria |
| `.carta [cantidad]` | Saca cartas de la baraja |
| `.chiste` | Un chiste malo (JokeAPI) |
| `.dato` | Dato curioso al azar |
| `.consejo` | Consejo al azar |
| `.aburrido` | Actividad para no aburrirte |
| `.tebakgambar [nivel\|evento] [número]` | Reto de adivinar la imagen (Tebak Gambar) |
| `.jawab` | Revela la respuesta del último reto |
| `.http <código>` | Gato con el significado del código HTTP |

### Grupos (solo administradores, salvo `.warns`)

| Comando | Qué hace |
|---------|----------|
| `.on` / `.off` | Activa o desactiva el bot en el grupo |
| `.antilink on \| off \| kick` | Avisa (o expulsa) a quien mande enlaces |
| `.welcome on \| off \| texto <mensaje>` | Bienvenida con `{nombre}` y `{grupo}` |
| `.warn @usuario [motivo]` | Suma un aviso y expulsa al llegar a `WARN_LIMIT` |
| `.warns` / `.resetwarns @usuario` | Ver o borrar avisos |
| `.kick @usuario` | Expulsa del grupo |
| `.mute` / `.unmute @usuario` | El bot ignora (o vuelve a atender) a ese usuario |
| `.tagall [mensaje]` / `.hidetag [mensaje]` | Menciona a todo el grupo, visible u oculto |
| `.grupo abrir \| cerrar \| bloquear \| desbloquear` | Abre o cierra el grupo (quién escribe) y su información |

Para expulsar, el bot tiene que ser **administrador** del grupo.

### Notas y extras

| Comando | Qué hace |
|---------|----------|
| `.save <nombre> <texto>` | Guarda una nota en el chat |
| `.nota <nombre>` / `.notas` / `.delnota <nombre>` | Consultar, listar y borrar notas |
| `.afk [motivo]` | Avisa cuando te mencionen (`.afk off` para quitarlo) |
| `.setreply hola => ¡Hola!` | Respuesta automática del chat |
| `.delreply <texto>` / `.replies` | Ver y borrar respuestas automáticas |

Las notas y las respuestas automáticas son por chat (grupo o privado).

## Variables de entorno

| Variable       | Por defecto | Descripción |
|----------------|-------------|-------------|
| `PHONE`        | —           | Número para la vinculación (obligatorio la primera vez) |
| `PREFIX`       | `#/!`       | Prefijos de comandos (solo se aceptan `#`, `/` y `!`) |
| `DB_PATH`      | `sessions/botgo.db` | Archivo de sesión SQLite |
| `OWNER_NUMBER` | —           | Dueño del bot: restringe `.update` y cuenta como admin |
| `LOG_LEVEL`    | `ERROR`     | `DEBUG`, `INFO`, `WARN` o `ERROR` |
| `LOG_MESSAGES` | `on`        | Muestra en consola cada mensaje recibido (hora, remitente, chat, tipo y texto) y cada comando ejecutado; `off` lo silencia |
| `CONSOLE_ANIM` | `on`        | Consola temática Gawr Gura: paleta cian y rosa, marco con ola y tiburón, un tiburón que surca la ola de espera, tarjetas de mensajes con decoraciones marinas y CPU/RAM del dispositivo, memoria del bot y gorutinas en tiempo real; al actualizar muestra una animación especial con la versión nueva, barra de progreso real y el tiburón nadando. Se adapta al ancho de la terminal y `off` deja el log plano |
| `WARN_LIMIT`   | `3`         | Avisos antes de expulsar |
| `AI_API_KEY`   | —           | Clave de la IA propia; sin ella `.ai` usa DeepSeek gratis |
| `AI_BASE_URL`  | `https://api.z.ai/api/paas/v4` | Base OpenAI-compatible |
| `AI_MODEL`     | `glm-4.5-air` | Modelo por defecto |
| `AI_MODELS`    | `glm-4.5-air,glm-4.6` | Modelos permitidos (allowlist) |
| `AUTO_UPDATE`  | `on`        | `off` desactiva la actualización automática desde las releases |
| `UPDATE_INTERVAL` | `6`      | Horas entre comprobaciones de versión |
| `CLEAN_INTERVAL` | `6`        | Horas entre limpiezas de archivos temporales |
| `CLEAN_AFTER`  | `3`         | Horas que se conserva una descarga temporal |
| `ERROR_REPORT` | `on`        | `off` deja los errores solo en `sessions/errores.log` (no los sube al repositorio) |
| `ERROR_REPORT_MIN` | `10`    | Minutos mínimos entre subidas del reporte de errores |
| `ERROR_REPORT_MAX` | `40`    | Errores que guarda `errores/ultimos.md` |
| `GITHUB_TOKEN` | —           | Token del repositorio: **Contents: Read** para `.update` y la actualización automática, y **Contents: Read and write** si quieres que los errores se suban a `errores/ultimos.md` |

## Rendimiento

Pensado para crecer con más comandos:

- **Respuesta inmediata, sin límites.** Cada mensaje se atiende en su propia goroutine: no hay
  cola, ni workers, ni retraso humano, ni *cooldown*, ni tope de comandos o descargas en paralelo.
  El bot contesta de una a cualquier mensaje, en Termux y fuera de él.
- **Sin Internet:** la consola pasa sola a `📡 Sin Internet · reconectando` con una animación de señal, burbujas y el tiburón, sin cerrar el bot. Un vigilante revisa la conexión cada 8 s y reintenta; al volver la red se reconecta y sigue donde estaba. Si el corte ocurre al arrancar con sesión guardada, ya no se cierra con error. También se activa con los eventos de desconexión y de keepalive agotado.
- SQLite en **WAL** con `synchronous=NORMAL`, `busy_timeout` y 16 MB de caché: sin bloqueos y
  con muchas menos escrituras a disco.
- Prefijos con lookup directo (array), parseo sin regex ni asignaciones extra.
- Logs de whatsmeow apagados por defecto (solo errores), menores a nivel `ERROR`.
- Comandos en un registro con metadatos: agregar uno nuevo es una entrada en `initCommands`.
- Caché en memoria de configuración de grupos, miembros (30 s) y respuestas automáticas, para no
  consultar SQLite en cada mensaje.
- Caché acotada de imágenes/videos recientes (300) para poder convertir en sticker el mensaje citado.
- Dependencias nuevas en Go puro (`gowebp`, `skip2/go-qrcode`, `golang.org/x/image`): sin cgo, así
  que Termux sigue compilando igual.
- Descargas limitadas a 2 en paralelo, con timeout y carpeta temporal por descarga.
