# goIVR — marcador automático IVR "Marca 1" para Asterisk

`goivr` es un binario único escrito en Go que orquesta campañas de llamadas
salientes a través de **AMI** (Asterisk Manager Interface) con control estricto
de CPS y de canales simultáneos, detecta si el destinatario pulsó `1` y dispara
un **webhook HTTP** por cada lead interesado.

- **Sin dependencias de runtime:** SQLite compilado dentro (driver `modernc.org/sqlite`, puro Go, sin CGo) y cliente AMI sobre TCP nativo. El único requisito en el host es conectividad con el puerto del manager de Asterisk.
- **Sin pérdida de progreso:** cada estado se persiste en SQLite; reiniciar el proceso no remarca leads terminados.
- **Sin pérdida de leads interesados:** el webhook se escribe en una cola durable (tabla `webhook_queue`) en la misma ruta de código que marca el lead `INTERESTED_1`, y se reintenta con backoff persistido.

---

## 1. Instalación

Requisitos: Go 1.22 o superior (probado con 1.27).

```bash
git clone <repo> goIVR && cd goIVR
go build -o goivr ./cmd/goivr          # binario local
go build -trimpath -ldflags "-s -w" -o /usr/local/bin/goivr ./cmd/goivr
```

Cross-compilación sin toolchain C (gracias al driver pure-Go):

```bash
GOOS=linux   GOARCH=amd64 go build -o goivr-linux-amd64 ./cmd/goivr
GOOS=linux   GOARCH=arm64 go build -o goivr-linux-arm64 ./cmd/goivr
GOOS=windows GOARCH=amd64 go build -o goivr.exe ./cmd/goivr
```

Verificación y pruebas (no necesitan Asterisk):

```bash
go vet ./... && go build ./... && go test ./...
```

---

## 2. Estructura del proyecto

```
goIVR/
├── cmd/goivr/main.go            # entry point: cli.Execute()
├── internal/
│   ├── cli/                     # comandos cobra: init, import, run, status, export, version
│   │   ├── root.go              # root command, --db, logger, apertura del store
│   │   ├── init.go              # crea DB + esquema
│   │   ├── import.go            # importa CSV a una campaña
│   │   ├── leads.go             # parser CSV + normalización de teléfonos
│   │   ├── run.go               # orquestación: store + AMI + dialer + webhooks + señales
│   │   ├── status.go            # resumen tabular de la campaña
│   │   └── export.go            # exporta resultados a CSV
│   ├── ami/                     # cliente AMI
│   │   ├── message.go           # parser de paquetes \r\n\r\n y tipo Message
│   │   └── client.go            # login, reconexión con backoff, dispatcher ActionID/eventos
│   ├── dialer/                  # motor de marcación
│   │   ├── dialer.go            # semáforo de canales, originate async, shutdown limpio
│   │   ├── ratelimit.go         # CPSLimiter (token bucket estricto, burst=1)
│   │   └── correlator.go        # eventos AMI → estado del lead + cola de webhooks
│   ├── store/                   # persistencia SQLite
│   │   ├── schema.sql           # DDL embebido con go:embed
│   │   ├── store.go             # migraciones + acceso a datos
│   │   └── states.go            # estados de lead (única fuente de verdad)
│   └── webhook/dispatcher.go    # workers HTTP sobre la cola durable
├── docs/asterisk/
│   ├── extensions.conf          # dialplan de ejemplo (contrato de la campaña)
│   └── manager.conf             # usuario AMI y permisos recomendados
└── go.mod / go.sum
```

---

## 3. Cómo funciona

```
CSV ──import──▶ SQLite(leads) ──run──▶ Dialer ──Originate(async)──▶ Asterisk
                                        │                             │
                                        │◀──── eventos AMI ───────────┘
                                        │   Newchannel/VarSet/Up/DTMFEnd/Hangup
                                        ▼
                              Correlator ──▶ leads(state) + call_logs
                                        └──▶ webhook_queue ──▶ POST JSON
```

1. **`import`** normaliza y deduplica los teléfonos (`UNIQUE(campaign_id, phone)`) y los inserta como `PENDING`.
2. **`run`** revierte a `PENDING` cualquier lead que quedó en `DIALING`/`RINGING`/`IN_CALL` de una ejecución anterior (ningún canal AMI sobrevive al proceso que lo creó), y luego va reclamando lotes de leads pendientes.
3. Cada lead pasa por el **semáforo de canales** (`--max-channels`) y por el **limitador de CPS** antes de enviar `Originate` con `Async: true`, `Variable: LEAD_ID=<id>` y `Variable: CAMPAIGN_ID=<id>`.
4. El **correlacionador** escucha el flujo AMI y liga `Uniqueid ↔ lead` mediante `VarSet(LEAD_ID)`; si ve `DTMFEnd Digit: 1` **o** `VarSet(MARCA_UNO=1)` marca el interés y encola el webhook; al `Hangup`/`OriginateResponse` fija el estado final, escribe `call_logs` y libera el slot del canal.
5. El **dispatcher de webhooks** drena la cola con N workers y reintentos con backoff (1m, 5m, 30m; tras 5 intentos el job queda `DEAD`, visible en la tabla).

### Estados del lead

| Estado | Significado |
| --- | --- |
| `PENDING` | Sin marcar (o revertido tras un reinicio) |
| `DIALING` | `Originate` enviado, sin resultado aún |
| `RINGING` | Canal creado, ligado al lead |
| `IN_CALL` | Canal contestado (`Up`) |
| `INTERESTED_1` | El destinatario pulsó `1` → se encola webhook |
| `ANSWERED_NO_DTMF` | Contestó pero no pulsó nada |
| `NO_ANSWER` | No contestó (cause 19 / `NO ANSWER`) |
| `BUSY` | Ocupado (cause 17 / `BUSY`) |
| `FAILED` | Originate rechazado, `CHANUNAVAIL`, `CONGESTION`, etc. |

Solo los estados transitorios (`DIALING`, `RINGING`, `IN_CALL`) se revierten al arrancar; los terminales nunca se remarcan en una nueva ejecución.

---

## 4. Uso de la CLI

Todos los comandos aceptan los flags globales `--db` (por defecto `./goivr.db`), `--log-level` (`debug|info|warn|error`) y `--log-format` (`text|json`). Los logs van a **stderr**; `status`/`export` escriben datos en **stdout**.

### 4.1 `init` — crear la base de datos

```bash
goivr init
# database ready: /ruta/goivr.db
# tables: campaigns, leads, call_logs, webhook_queue
```

Idempotente: sobre una base existente solo aplica migraciones pendientes (`PRAGMA user_version`). La BD se abre en modo WAL con `busy_timeout=5000`, así que `status` puede leer mientras `run` escribe.

### 4.2 `import` — cargar números desde CSV

```bash
goivr import --campaign promo-enero --file leads.csv --create
# campaign: promo-enero (id 1)
# inserted: 1200
# duplicates skipped: 14
# malformed rows skipped: 3
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID numérico o nombre de campaña (obligatorio) |
| `--file` | — | CSV de entrada (obligatorio) |
| `--create` | `false` | Crea la campaña si no existe |
| `--min-digits` | `6` | Descarta números con menos dígitos |
| `--dry-run` | `false` | Solo parsea y reporta, sin escribir |

Formato del CSV: primera columna teléfono, segunda (opcional) nombre. La cabecera se detecta y se salta sola; se eliminan espacios, guiones, puntos y paréntesis, se conserva un `+` inicial. Reimportar el mismo archivo no duplica nada.

```csv
phone,name
+34 600 111 222,Ana López
+34 600 111 333,Bob
600111444,Carol
```

### 4.3 `run` — lanzar la campaña

```bash
export GOIVR_AMI_SECRET='...'          # evita dejar el secreto en el historial
goivr run \
  --campaign promo-enero \
  --trunk PJSIP/troncal_salida \
  --context ivr-marca1 \
  --exten s \
  --cps 5 \
  --max-channels 20 \
  --webhook https://n8n.example.com/webhook/leads \
  --ami-host 10.0.0.10 --ami-port 5038 --ami-user goivr
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña (obligatorio) |
| `--trunk` | campaña | Trunk de salida, ej. `PJSIP/troncal_salida` o `SIP/troncal_salida` |
| `--context` | campaña / `ivr-marca1` | Contexto del dialplan |
| `--exten` | campaña / `s` | Extensión del dialplan |
| `--cps` | `1` | Llamadas por segundo máximas (`0` desactiva el límite) |
| `--max-channels` | `10` | Canales simultáneos máximos |
| `--webhook` | campaña | URL que recibe el POST por cada lead que pulse `1` |
| `--webhook-workers` | `4` | Entregas HTTP en paralelo |
| `--drain-timeout` | `60s` | Espera máxima a los canales activos al apagar |
| `--batch-size` | `2 × max-channels` | Leads reclamados por consulta |
| `--originator` | vacío | Caller ID presentado |
| `--number-prefix` | vacío | Prefijo literal antepuesto al teléfono **solo al marcar** (ej. `69` para `SIP/Concentratrunk3/69…`) |
| `--ami-host/--ami-port/--ami-user/--ami-secret` | `127.0.0.1`/`5038`/`goivr`/`$GOIVR_AMI_SECRET` | Credenciales AMI |
| `--dry-run` | `false` | Muestra la configuración efectiva, el canal del primer lead, y sale |

`trunk`, `context`, `exten` y `webhook` se **persisten** en la fila de la campaña; los flags tienen precedencia sobre los valores guardados, así que la segunda ejecución puede ser solo `goivr run --campaign promo-enero --cps 8`.

`--number-prefix` **no se persiste** (es configuración de la ejecución, no del dato): hay que pasarlo en cada `run` que lo necesite. El número guardado en `leads` y el que devuelve `export` son siempre los importados.

### Prefijo de número: troncales que exigen prefijo de ruta

Algunos switches —el caso típico es Vicidial con `Dial(SIP/Concentratrunk3/69${EXTEN:3})`— no aceptan el número "tal cual", sino con un prefijo de ruta delante. En vez de "ensuciar" el CSV o la base de datos, indícalo al marcar:

```bash
goivr run --campaign promo --trunk SIP/Concentratrunk3 --number-prefix 69 --cps 1 --max-channels 1
# con un lead 5551234567, el Originate sale como: Channel: SIP/Concentratrunk3/695551234567
```

Comprueba la traducción sin gastar llamadas: `--dry-run` imprime el canal que se enviaría para el primer lead del CSV (y `no leads imported yet` si aún no has importado).

```bash
goivr run --campaign promo --trunk SIP/Concentratrunk3 --number-prefix 69 --dry-run
# dry run: campaign=promo trunk=SIP/Concentratrunk3 number-prefix="69" context=ivr-marca1 ...
# dry run: channel sample 5551234567 -> SIP/Concentratrunk3/695551234567
```

El prefijo se normaliza (`" 69 "` → `"69"`), se aplica **después** del `/` del trunk y **antes** del teléfono, y `--trunk` sigue siendo obligatorio. Ojo: al marcar directo contra el peer te saltas cualquier `AGI(...)`/transformación de tu dialplan de Vicidial; si necesitas eso, el camino es `--trunk Local` con correlación por `Linkedid`, que esta versión no soporta.

**Cierre limpio:** `SIGINT`/`SIGTERM` (Ctrl-C) detiene el origen de nuevas llamadas, espera hasta `--drain-timeout` a que cierren los canales activos (los que sigan abiertos se persisten como `FAILED`), drena la cola de webhooks hasta 30s y cierra la BD. El proceso imprime un resumen final.

**Reconexión:** si Asterisk o la red caen, el cliente AMI reintenta con backoff exponencial (1s → 30s, con jitter) y re-hace `Login`; mientras no hay sesión, el dialer **no reclama** leads, de modo que quedan `PENDING` para el reintento.

### 4.4 `status` — progreso de la campaña

```bash
goivr status --campaign promo-enero
# campaign: promo-enero (id 1)
# created:  2026-01-15 09:00:00Z
#
# METRIC           COUNT  SHARE
# total            1200   100.0%
# pending          834    69.5%
# in progress      5      0.4%
# pressed 1        41     3.4%
# answered, no 1   120    10.0%
# no answer        180    15.0%
# busy             15     1.3%
# failed           5      0.4%
# webhooks queued  0
# webhooks dead    0
```

No necesita AMI: es un snapshot de SQLite, seguro de ejecutar mientras `run` trabaja.

### 4.5 `export` — resultados a CSV

```bash
goivr export --campaign promo-enero --out resultados.csv
goivr export --campaign promo-enero --only-interested --out interesados.csv
# 41 rows written to interesados.csv
```

Columnas: `phone,name,state,attempts,interested_at,last_uniqueid`.

### 4.6 `version`

```bash
goivr version            # goivr 0.1.0
```

---

## 5. Configuración de Asterisk

### 5.1 `manager.conf`

Usuario con `write = originate` y `read = all` (necesario para ver `VarSet`/`DTMFEnd` de canales que la sesión AMI no creó). El archivo completo, con notas de seguridad y una variante endurecida con `eventfilter`, está en [`docs/asterisk/manager.conf`](docs/asterisk/manager.conf).

```ini
[general]
enabled = yes
port = 5038
bindaddr = 127.0.0.1

[goivr]
secret = cambia_este_secret
write = originate
read = all
```

Recarga y comprobación:

```bash
asterisk -rx "manager reload"
asterisk -rx "manager show user goivr"
```

### 5.2 `extensions.conf`

El dialplan es el **contrato** de la campaña: reproducir el audio, escuchar un dígito y, si es `1`, ejecutar `Set(MARCA_UNO=1)`. Ejemplo completo en [`docs/asterisk/extensions.conf`](docs/asterisk/extensions.conf); bloque mínimo:

```ini
[ivr-marca1]
exten => s,1,Answer()
 same => n,Background(mensaje_marca1)   ; permite DTMF durante el audio
 same => n,WaitExten(5)

exten => 1,1,Set(MARCA_UNO=1)           ; ← lo que goivr detecta
 same => n,Playback(gracias_por_participar)
 same => n,Hangup()

exten => t,1,Hangup()                   ; timeout → ANSWERED_NO_DTMF
exten => i,1,Hangup()                   ; otro dígito
```

`LEAD_ID` y `CAMPAIGN_ID` los inyecta `goivr` en el `Originate`; no hay que declararlos.

Recarga: `asterisk -rx "dialplan reload"`.

---

## 6. Prueba end-to-end

1. **Preparar Asterisk** (local o en un contenedor): copiar los dos ejemplos de `docs/asterisk/` a `/etc/asterisk/`, poner un audio de prueba como `/var/lib/asterisk/sounds/es/mensaje_marca1.gsm`, recargar y verificar el usuario AMI.
2. **Listener del webhook** para ver llegar los POST:

   ```bash
   python3 -m http.server 8080 --bind 127.0.0.1   # no imprime el body, pero valida la conexión
   ```
   o un receptor que sí lo muestre:

   ```bash
   while true; do ncat -l 8080 -c 'printf "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"'; done
   ```

3. **Campaña con tu propio móvil:**

   ```bash
   printf 'phone,name\n+34600111222,Yo\n' > yo.csv
   goivr init
   goivr import --campaign prueba --file yo.csv --create
   GOIVR_AMI_SECRET='...' goivr run --campaign prueba \
     --trunk PJSIP/troncal_salida --cps 1 --max-channels 1 \
     --webhook http://127.0.0.1:8080/leads --log-level debug
   ```

4. **Contestar y pulsar `1`:** en los logs aparece `dialer: lead pressed 1`; el listener recibe el JSON:

   ```json
   {"campaign_id":1,"lead_id":1,"phone":"+34600111222","state":"INTERESTED_1","timestamp":"2026-01-15T09:30:12Z"}
   ```

5. **Comprobar el resultado persistido:**

   ```bash
   goivr status --campaign prueba
   goivr export --campaign prueba --only-interested --out interesados.csv
   ```

6. **Probar la resiliencia:** cortar y relanzar `run` a mitad de campaña (los `DIALING`/`IN_CALL` vuelven a `PENDING`), reiniciar Asterisk durante la campaña (verás `ami: disconnected, retrying` y el dialer pausado) y apagar con `--webhook` apuntando a un puerto cerrado para ver los reintentos con backoff y, agotados los intentos, el job en `DEAD`.

---

## 7. Esquema SQLite

```sql
campaigns(id, name UNIQUE, trunk, context, exten, webhook_url, created_at)
leads(id, campaign_id → campaigns, phone, name, state, attempts,
      last_uniqueid, interested_at, updated_at, UNIQUE(campaign_id, phone))
call_logs(id, campaign_id, lead_id, action_id, uniqueid, outcome,
          hangup_cause, started_at, finished_at)
webhook_queue(id, lead_id, campaign_id, phone, url, payload, attempts,
              state, next_attempt_at, sent_at, last_error, created_at)

CREATE INDEX idx_leads_campaign_state ON leads (campaign_id, state);
CREATE INDEX idx_call_logs_lead       ON call_logs (lead_id);
CREATE INDEX idx_call_logs_uniqueid   ON call_logs (uniqueid);
CREATE INDEX idx_webhook_queue_due    ON webhook_queue (state, next_attempt_at);
CREATE INDEX idx_webhook_queue_lead   ON webhook_queue (lead_id);
```

El DDL completo y comentado está en `internal/store/schema.sql`; se aplica con `goivr init` y en cada arranque (idempotente).

Consultas útiles:

```bash
sqlite3 goivr.db "SELECT state, COUNT(*) FROM leads GROUP BY state ORDER BY 2 DESC;"
sqlite3 goivr.db "SELECT phone, attempts, last_error FROM webhook_queue WHERE state='DEAD';"
sqlite3 goivr.db "SELECT phone, outcome, hangup_cause FROM call_logs ORDER BY id DESC LIMIT 20;"
```

---

## 8. Operación y rendimiento

- **Dimensionar CPS y canales:** `--max-channels` limita las llamadas simultáneas (y por tanto la RAM y la carga del trunk); `--cps` limita la tasa de origen. Un patrón habitual es `cps = max-channels / duración_media_esperada` para no encolar canales en Asterisk.
- **El limitador es estricto (burst = 1):** no hay ráfagas al arrancar, lo que protege al trunk y al proveedor.
- **Consumo:** el proceso mantiene en memoria solo el estado de las llamadas en vuelo (`map[uniqueid]*callState`); la verdad durable vive en SQLite.
- **Un solo `run` por campaña:** el claim de leads es atómico (`UPDATE … WHERE state='PENDING'`), pero dos procesos sobre la misma campaña duplican presión sobre el trunk sin beneficio.
- **Secretos:** usar `GOIVR_AMI_SECRET` en vez de `--ami-secret`, y limitar los permisos del archivo de la BD (`chmod 600 goivr.db`).

### Diagnóstico rápido

| Síntoma | Causa probable | Acción |
| --- | --- | --- |
| `could not reach AMI` | manager deshabilitado, puerto cerrado o credenciales | `manager show settings`, revisar `bindaddr` y firewall |
| `ami: login rejected` | `secret` o `read/write` mal en `manager.conf` | `manager show user goivr` |
| Leads `FAILED` en bloque | trunk mal escrito (`PJSIP/...`) o peer caído | `pjsip show endpoints`, `core show channels` |
| Nunca aparece `pressed 1` | audio con `Playback` en lugar de `Background`, o falta `Set(MARCA_UNO=1)` | revisar `extensions.conf`; `--log-level debug` muestra los `VarSet` |
| Webhooks en `DEAD` | endpoint caído más de 5 intentos | revisar `last_error`, reencolar manualmente con `UPDATE webhook_queue SET state='PENDING', attempts=0 …` |

---

## 9. Próximos pasos (fuera de la Fase 1)

- Panel web/API sobre la misma base de datos.
- Reintentos de leads `BUSY`/`NO_ANSWER` con límite configurable de intentos.
- Métricas Prometheus (`/metrics`) del dialer y de la cola de webhooks.
- Firma HMAC de los webhooks y modo `--only-interested` como campaña derivada.
