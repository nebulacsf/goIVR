# Instalación y despliegue

## Requisitos

| Componente | Versión / nota |
| --- | --- |
| Go | 1.22 o superior para **compilar** (el proyecto se desarrolla con 1.27) |
| Asterisk | Cualquier versión con AMI habilitado (el puerto por defecto es `5038`) |
| Host destino | **Nada**: SQLite va compilado dentro y el cliente AMI habla TCP directo |
| Red | Acceso al puerto del manager de Asterisk; nada más |

El binario resultante es autocontenido: no requiere CGo, ni librerías de sistema,
ni un motor de base de datos externo.

## Compilación

```bash
git clone <repo> goIVR && cd goIVR

go build -o goivr ./cmd/goivr                    # binario de desarrollo
go build -trimpath -ldflags "-s -w" -o /usr/local/bin/goivr ./cmd/goivr   # producción
```

`-trimpath` elimina rutas absolutas del binario y `-ldflags "-s -w"` quita la
tabla de símbolos y la información de depuración (binario más pequeño, sin
afectar al comportamiento).

Para fijar la versión que reporta `goivr version`:

```bash
go build -trimpath -ldflags "-s -w -X goivr/internal/cli.Version=1.2.3" -o goivr ./cmd/goivr
```

## Cross-compilación

Gracias al driver `modernc.org/sqlite` (puro Go), no hace falta toolchain C:

```bash
GOOS=linux   GOARCH=amd64 go build -o goivr-linux-amd64   ./cmd/goivr
GOOS=linux   GOARCH=arm64 go build -o goivr-linux-arm64   ./cmd/goivr
GOOS=linux   GOARCH=armv7 go build -o goivr-linux-armv7   ./cmd/goivr
GOOS=darwin  GOARCH=arm64 go build -o goivr-darwin-arm64  ./cmd/goivr
GOOS=windows GOARCH=amd64 go build -o goivr.exe           ./cmd/goivr
```

## Verificación de la compilación

```bash
gofmt -l . && go vet ./... && go build ./... && go test ./...
```

Ninguno de esos comandos necesita un Asterisk: las pruebas usan un servidor AMI
falso y `httptest`. Ver [pruebas.md](pruebas.md).

## Despliegue con systemd

Instalación típica en el mismo host que Asterisk (así el socket AMI nunca sale de
la máquina):

```bash
sudo install -m 0755 goivr /usr/local/bin/goivr
sudo adduser --system --group --no-create-home goivr
sudo mkdir -p /var/lib/goivr
sudo chown goivr:goivr /var/lib/goivr
sudo chmod 750 /var/lib/goivr
```

`/etc/systemd/system/goivr.service`:

```ini
[Unit]
Description=goIVR — marcador IVR "Marca 1" sobre Asterisk AMI
After=network-online.target asterisk.service
Wants=network-online.target

[Service]
Type=simple
User=goivr
Group=goivr
WorkingDirectory=/var/lib/goivr
Environment=GOIVR_AMI_SECRET=<secreto>
ExecStart=/usr/local/bin/goivr \
    --db /var/lib/goivr/goivr.db \
    --log-format json \
    run --campaign promo-enero --yes
# Con el nivel por defecto (error) el journal solo recibe fallos: un run sano
# no escribe nada. Añade --log-level info para tener una línea por transición de
# lead, o --debug para el rastro AMI completo (evento a evento, webhook a
# webhook). No dejes --debug fijo en producción: una campaña grande lo llena de
# ruido.

# SIGTERM dispara el cierre limpio: deja de originar, drena canales activos
# (--drain-timeout), entrega los webhooks pendientes y cierra la BD.
KillSignal=SIGTERM
TimeoutStopSec=180

Restart=on-failure
RestartSec=10s

# Endurecimiento básico
NoNewPrivileges=yes
PrivateTmp=yes
ProtectSystem=strict
ProtectHome=yes
ReadWritePaths=/var/lib/goivr

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now goivr
journalctl -u goivr -f          # los logs van a stderr, así que llegan aquí
```

`KillSignal=SIGTERM` es importante: el `run` espera hasta `--drain-timeout` para
que cierren los canales vivos. `TimeoutStopSec` debe ser mayor que ese valor (el
valor por defecto de `--drain-timeout` es `60s`, más 30 s de drenaje de webhooks,
más margen).

> **El secreto en la unidad.** La unidad solo lleva `run --campaign ... --yes`:
> toda la configuración, incluido el secreto AMI, vive en la base de datos desde
> `goivr setup`. Mantén `/var/lib/goivr/goivr.db` en `0600` y con propietario
> `goivr` porque contiene el secreto en texto plano. `Environment=GOIVR_AMI_SECRET=...`
> queda legible para quien pueda leer la unidad de sistema: si lo usas como
> respaldo, prefiere `EnvironmentFile=/etc/goivr.env` con `chmod 600` y propietario
> `root:root`; systemd lo lee como root y el proceso recibe la variable sin que el
> secreto esté en la unidad.

## Dónde viven los datos

| Qué | Ruta recomendada | Notas |
| --- | --- | --- |
| Binario | `/usr/local/bin/goivr` | |
| Base de datos | `/var/lib/goivr/goivr.db` | Se crea con `goivr init`; propietario `goivr`, `chmod 600` |
| Ficheros WAL | `/var/lib/goivr/goivr.db-wal`, `-shm` | Los crea SQLite; no borrar con el proceso activo |

`chmod 600 goivr.db` es obligatorio en la práctica: la base contiene teléfonos
(normalmente datos personales) y los payloads de los webhooks, y desde la versión
con `setup` también el secreto AMI en texto plano.

**Un solo `run` por campaña.** El claim de leads es atómico y protege contra
duplicados puntuales, pero dos procesos sobre la misma campaña duplican la
presión sobre el trunk sin ningún beneficio. Ver [operacion.md](operacion.md).

## Primer arranque

```bash
sudo -u goivr goivr --db /var/lib/goivr/goivr.db init
sudo -u goivr goivr --db /var/lib/goivr/goivr.db import --campaign promo-enero --file /tmp/leads.csv --create
sudo -u goivr goivr --db /var/lib/goivr/goivr.db setup --campaign promo-enero \
  --trunk SIP/Concentratrunk3 --number-prefix 69 --cps 1 --max-channels 1 \
  --webhook https://n8n.example.com/webhook/leads --ami-secret '...' --dry-run
```

El `--dry-run` imprime la configuración que se guardaría: quítalo para
persistirla y luego lanza `goivr run --campaign promo-enero --yes`. El resumen de
`run` incluye el canal que se enviaría para el primer lead, así que la
comprobación previa sigue disponible sin gastar una llamada.
