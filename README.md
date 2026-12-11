# 🦈 GuraBot — bot de WhatsApp en un solo archivo (Go)

Bot de WhatsApp con whatsmeow. Todo el bot vive en `main.go`.

## Instalar en Termux (un solo comando)

Abre Termux, pega esto y espera a que termine:

```bash
pkg update -y && pkg install -y golang git termux-api && { [ -d "$HOME/Botgo" ] || git clone https://github.com/autoaicode/Botgo.git "$HOME/Botgo"; } && { git -C "$HOME/Botgo" pull --ff-only --quiet || true; } && bash "$HOME/Botgo/setup.sh"
```

Después cierra la ventana de Termux y ábrela otra vez. El bot se clona, se compila y se enciende solo. La primera vez pide tu número por consola para vincular WhatsApp.

Las siguientes veces solo abres Termux: hace `git pull`, compila si hace falta y enciende el bot.

Para apagarlo: `Ctrl+C`.
