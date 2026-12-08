# Uso de la CLI

Referencia completa de los comandos de `goivr`. Para el flujo mínimo, ver el
[README](../README.md); aquí está el detalle de cada flag.

```bash
goivr [--db ruta] [--log-level nivel] [--log-format formato] <comando> [flags]
```

## Flags globales

| Flag | Default | Descripción |
| --- | --- | --- |
| `--db` | `./goivr.db` | Ruta del fichero SQLite. Todos los comandos abren la misma base |
| `--log-level` | `info` | `debug`, `info`, `warn` o `error` |
| `--log-format` | `text` | `text` o `json` (este último para `journald`/agregadores) |

**Convención de salida:** los logs van a **stderr**; los datos (`status`,
`export`, resúmenes de `import`) van a **stdout**. Así `goivr status … | awk`
funciona sin filtrar líneas de log.

---

## `init` — crear la base de datos

```bash
goivr init
# database ready: /ruta/goivr.db
# tables: campaigns, leads, call_logs, webhook_queue
```

Crea el fichero y aplica el esquema (tablas + índices). Es **idempotente**: sobre
una base existente solo aplica lo que falte según `PRAGMA user_version`, sin
tocar los datos. La base se abre en modo WAL con `busy_timeout=5000`, de modo que
`status` y `export` pueden leer mientras `run` escribe.

Sin flags propios.

---

## `import` — cargar números desde CSV

```bash
goivr import --campaign promo-enero --file leads.csv --create
# campaign: promo-enero (id 1)
# inserted: 1200
# duplicates skipped: 14
# malformed rows skipped: 3
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | Nombre de la campaña (obligatorio) |
| `--file` | — | CSV de entrada (obligatorio) |
| `--create` | `false` | Crea la campaña si no existe |
| `--min-digits` | `6` | Descarta números con menos dígitos que esto |
| `--dry-run` | `false` | Solo parsea y reporta; no escribe en la base |

### Formato del CSV de entrada

Primera columna: teléfono (obligatorio). Segunda columna: nombre (opcional).
Columnas extra se ignoran. Filas con distinto número de columnas no rompen la
importación.

```csv
phone,name
+34 600 111 222,Ana López
+34 600 111 333,Bob
600111444,Carol
```

Reglas de parseo:

- **Cabecera autodetectada**: si la primera celda de la primera fila no contiene
  ningún dígito, se trata como cabecera y se salta (`phone`, `Phone Number`, …).
- **Normalización**: se eliminan espacios, guiones, puntos, paréntesis y tabuladores;
  se conserva un `+` inicial. `+34 600-111-222` → `+34600111222`.
- **Filas inválidas**: sin dígitos o con menos de `--min-digits` se cuentan como
  *malformed* y se listan (las 10 primeras) después del resumen.
- **Deduplicación doble**: dentro del fichero y contra la base, vía
  `UNIQUE(campaign_id, phone)`. Reimportar el mismo CSV es inocuo: todo sale como
  *duplicates skipped*.

El teléfono se guarda **tal cual se importó**. Cualquier prefijo de ruta se aplica
solo al marcar (`--number-prefix` de `run`), nunca en la base: `export` devuelve
siempre el número original.

---

## `run` — lanzar la campaña

```bash
export GOIVR_AMI_SECRET='...'          # evita el secreto en el historial de shell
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
| `--trunk` | campaña | Trunk de salida: `<tecnología>/<peer>`, ej. `PJSIP/troncal_salida` o `SIP/Concentratrunk3` |
| `--number-prefix` | vacío | Prefijo literal antepuesto al teléfono **solo al marcar** (no se persiste) |
| `--context` | campaña / `ivr-marca1` | Contexto del dialplan donde entra la llamada contestada |
| `--exten` | campaña / `s` | Extensión del dialplan |
| `--cps` | `1` | Llamadas por segundo máximas (`0` desactiva el límite) |
| `--max-channels` | `10` | Canales simultáneos máximos |
| `--webhook` | campaña | URL que recibe un POST por cada lead que pulse `1` |
| `--webhook-workers` | `4` | Entregas HTTP en paralelo |
| `--drain-timeout` | `60s` | Espera máxima a los canales activos al apagar |
| `--call-timeout` | `120s` | Cierra como `FAILED` una llamada que no recibe evento final en este tiempo (watchdog) |
| `--batch-size` | `2 × max-channels` | Leads reclamados de SQLite por consulta |
| `--originator` | vacío | Caller ID presentado (header `CallerID` del `Originate`) |
| `--ami-host` | `127.0.0.1` | Host del manager de Asterisk |
| `--ami-port` | `5038` | Puerto del manager |
| `--ami-user` | `goivr` | Usuario AMI |
| `--ami-secret` | `$GOIVR_AMI_SECRET` | Secreto AMI |
| `--dry-run` | `false` | Muestra la configuración efectiva y el canal del primer lead, y sale |

### Precedencia de parámetros

`trunk`, `context`, `exten` y `webhook` **se persisten** en la fila de la campaña.
Los flags tienen precedencia sobre lo guardado, así que las siguientes
ejecuciones pueden ser mínimas:

```bash
goivr run --campaign promo-enero --cps 8
```

`--number-prefix`, `--cps` y `--max-channels` **no** se persisten: son parámetros
de ejecución y hay que pasarlos cada vez.

### Cómo se construye el canal

```
Channel: <trunk>/<number-prefix><teléfono>
```

| Trunk | Prefijo | Teléfono en la base | `Channel:` enviado |
| --- | --- | --- | --- |
| `PJSIP/troncal_salida` | — | `5551234567` | `PJSIP/troncal_salida/5551234567` |
| `SIP/Concentratrunk3` | `69` | `5551234567` | `SIP/Concentratrunk3/695551234567` |

El prefijo se normaliza (`" 69 "` → `"69"`). Ver el caso de Vicidial en
[configuracion.md](configuracion.md#prefijo-de-ruta-troncales-que-lo-exigen).

Comprueba la traducción sin gastar llamadas:

```bash
goivr run --campaign promo-enero --trunk SIP/Concentratrunk3 --number-prefix 69 --dry-run
# dry run: campaign=promo-enero trunk=SIP/Concentratrunk3 number-prefix="69" context=ivr-marca1 exten=s cps=1.00 max-channels=10 webhook="" ami=goivr@127.0.0.1:5038
# dry run: channel sample 5551234567 -> SIP/Concentratrunk3/695551234567
```

`--dry-run` no necesita credenciales AMI ni conexión: es la comprobación previa
recomendada antes de la primera llamada real.

### Comportamiento durante la ejecución

- **Reversión de transitorios**: al arrancar, los leads que quedaron en
  `DIALING`/`RINGING`/`IN_CALL` (por un `kill -9` o un corte) vuelven a `PENDING`.
  Ningún canal AMI sobrevive al proceso que lo creó, así que esos estados son
  siempre obsoletos.
- **Reanudación de webhooks**: los jobs en `SENDING` de un proceso anterior vuelven
  a `PENDING` para reintentarse.
- **Pausa sin AMI**: mientras no haya sesión AMI, el dialer **no reclama** leads;
  quedan `PENDING` y se retoman al reconectar.
- **Progreso**: cada `15s` se emite una línea de log con `originated`, `in_flight`,
  `interested` y `completed`.
- **Watchdog por llamada**: si una llamada no recibe evento final en
  `--call-timeout`, se marca `FAILED`, se libera su slot y se emite un `WARN` con
  `lead_id` y `uniqueid`. Es la señal de que Asterisk no entregó el evento
  (`Hangup`/`OriginateResponse`) o de que la correlación falló.
- **Rechazo de `Originate`**: si Asterisk rechaza la acción (`Response: Error`), no
  hay canal ni eventos. El lead vuelve a `PENDING`, su slot se libera, se escribe
  un `call_logs` con `outcome = ORIGINATE_REJECTED` y el `hangup_cause` que envía
  Asterisk, y el `run` termina con código de salida 1 sin quemar el resto de la
  lista: es un error de configuración (trunk, contexto, extensión o peer), no un
  resultado telefónico.

### Cierre limpio

`SIGINT`/`SIGTERM` (Ctrl-C) ejecuta, en orden:

1. deja de originar llamadas nuevas;
2. espera hasta `--drain-timeout` a que cierren los canales activos (los que sigan
   abiertos se persisten como `FAILED` con causa `shutdown`);
3. entrega los webhooks pendientes durante un máximo de 30 s;
4. imprime un resumen (`total`, `pending`, `pressed1`, `no_answer`, `busy`, `failed`)
   y cierra la base.

---

## `status` — progreso de la campaña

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

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña (obligatorio) |

No necesita AMI: es un snapshot de SQLite, seguro de ejecutar mientras `run`
trabaja sobre la misma base.

`webhooks queued` y `webhooks dead` cuentan la tabla `webhook_queue` **completa**,
no filtrada por campaña; en un despliegue con una sola campaña activa coinciden.

---

## `export` — resultados a CSV

```bash
goivr export --campaign promo-enero --out resultados.csv
goivr export --campaign promo-enero --only-interested --out interesados.csv
# 41 rows written to interesados.csv
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña (obligatorio) |
| `--out` | — | CSV de destino (obligatorio; se sobrescribe) |
| `--only-interested` | `false` | Solo leads en estado `INTERESTED_1` |

### Formato del CSV de exportación

```csv
phone,name,state,attempts,interested_at,last_uniqueid
+34600111222,Ana López,INTERESTED_1,1,2026-01-15T09:30:12Z,1699999999.42
600111444,Carol,PENDING,0,,
```

| Columna | Contenido |
| --- | --- |
| `phone` | Teléfono importado, sin prefijos de ruta |
| `name` | Nombre de la segunda columna del CSV de entrada (vacío si no había) |
| `state` | Estado del lead (ver [arquitectura.md](arquitectura.md#estados-del-lead)) |
| `attempts` | Número de intentos finalizados |
| `interested_at` | Timestamp RFC3339 del momento en que pulsó `1` (vacío si no) |
| `last_uniqueid` | Último `Uniqueid` de Asterisk asociado al lead |

---

## `version`

```bash
goivr version            # goivr 0.1.0
```

El valor se puede fijar al compilar con
`-ldflags "-X goivr/internal/cli.Version=1.2.3"`.

---

## Autocompletado

`goivr completion bash|zsh|fish|powershell` genera el script de autocompletado
que aporta cobra. Ejemplo para bash:

```bash
goivr completion bash | sudo tee /etc/bash_completion.d/goivr > /dev/null
```
