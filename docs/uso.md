# Uso de la CLI

Referencia completa de los comandos de `goivr`. Para el flujo mínimo, ver el
[README](../README.md); aquí está el detalle de cada flag.

```bash
goivr [--db ruta] [--debug] [--log-level nivel] [--log-format formato] <comando> [flags]
```

## Flags globales

| Flag | Default | Descripción |
| --- | --- | --- |
| `--db` | `./goivr.db` | Ruta del fichero SQLite. Todos los comandos abren la misma base |
| `--debug` | desactivado | Detalle de depuración: movimientos AMI crudos (`Newchannel`, `VarSet`, `MARCA_UNO`), cada `Originate` aceptado y cada webhook entregado. Gana sobre `--log-level` |
| `--log-level` | `error` | `debug`, `info`, `warn` o `error`; `debug` es equivalente a `--debug`. Por defecto solo se imprimen fallos: un `run` normal es mudo mientras marca. `--log-level info` recupera la línea por transición de lead |
| `--log-format` | `text` | `text` o `json` (este último para `journald`/agregadores) |

**Convención de salida:** los logs van a **stderr**; los datos (`status`,
`export`, resúmenes de `import`) van a **stdout**. Así `goivr status … | awk`
funciona sin filtrar líneas de log.

**Qué se ve en pantalla durante `run`:** con el nivel por defecto (`error`) un
`run` en marcha **no imprime absolutamente nada**: ni tráfico AMI, ni líneas de
lead, ni progreso. Es lo que permite lanzarlo con `screen`, `&` o `systemd` y
consultar el avance con `goivr status`. Solo se imprime el resumen previo a
arrancar y, si algo falla de verdad, el `ERROR` correspondiente.

Con `--log-level info` se añade el movimiento de los leads —una línea
`dialer: lead state` por transición (`DIALING`, `RINGING`, `IN_CALL`,
`INTERESTED_1` y el estado final), `dialer: lead pressed 1` cuando alguien pulsa
`1` y `dialer: progress` cada 15 s. Con `--debug` aparecen además los movimientos
AMI (`Newchannel`, `VarSet`, `MARCA_UNO`), el aceptado de cada `Originate`, la
correlación y cada webhook entregado. En ningún nivel se imprimen los eventos AMI
de canales que no son de goivr: los de Vicidial, colas o troncales ajenas no
producen ninguna línea.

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
# list: promo-enero (id 1)
# inserted: 1200
# duplicates skipped: 14
# malformed rows skipped: 3
```

Sin `--list`, los números aterrizan en la lista llamada como la campaña, que es
la que crea la migración a v5 y la que se crea al vuelo si falta: los scripts
anteriores a las listas siguen funcionando sin tocar nada.

La carga diaria publica una lista nueva por día:

```bash
goivr import --campaign promo --list 2026-06-01 --create-list --file leads.csv
# campaign: promo (id 1)
# list: 2026-06-01 (id 7)
# inserted: 1200
# duplicates skipped: 14
```

La deduplicación es por lista (`UNIQUE (list_id, phone)`), así que el mismo
teléfono puede marcarse otra vez en una lista posterior de la misma campaña. El
importador cuenta los números del CSV que ya están en otra lista `ACTIVE` de la
campaña y avisa; no bloquea, porque el criterio es del operador:

```
warning: 3 number(s) also exist in other ACTIVE list(s) of this campaign: 2026-05-31
         both lists will call them in the same run; `goivr lists pause` the one you do not want dialed
```

Varios ficheros de una vez: las rutas van como argumentos posicionales y el glob
lo expande el shell.

```bash
goivr import --campaign promo-enero --create enero/*.csv
# campaign: promo-enero (id 1)
# files: 3
# inserted: 3180
# duplicates skipped: 220
# malformed rows skipped: 7
# per file:
#   enero/lunes.csv: parsed 1200, inserted 1180, duplicates 20, malformed 3
#   enero/martes.csv: parsed 1300, inserted 1200, duplicates 100, malformed 2
#   enero/miercoles.csv: parsed 900, inserted 800, duplicates 100, malformed 2
```

Si la ruta lleva comodines y llega sin expandir (glob entrecomillado, `cron`,
Windows), `goivr` la expande con `filepath.Glob`; un patrón que no casa con nada
es un error explícito, no un silencio.

| Flag / argumento | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | Nombre de la campaña (obligatorio) |
| `--list` | nombre de la campaña | Lista destino; se crea al vuelo solo si es la de por defecto |
| `--create-list` | `false` | Crea `--list` si no existe |
| `--warn-overlap` | `true` | Avisa de números que ya están en otra lista `ACTIVE` de la campaña |
| *(argumentos)* | — | Rutas CSV, una o varias (`dir/*.csv`) |
| `--file` | — | CSV de entrada; alias compatible y repetible |
| `--create` | `false` | Crea la campaña si no existe |
| `--min-digits` | `6` | Descarta números con menos dígitos que esto |
| `--dry-run` | `false` | Solo parsea y reporta (total y desglose por fichero); no escribe en la base |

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
- **Deduplicación doble**: dentro del fichero y contra la lista destino, vía
  `UNIQUE(list_id, phone)`. Reimportar el mismo CSV en la misma lista es inocuo:
  todo sale como *duplicates skipped*. En otra lista de la misma campaña el
  número vuelve a entrar como lead nuevo.

El teléfono se guarda **tal cual se importó**. Cualquier prefijo de ruta se aplica
solo al marcar (el `--number-prefix` guardado por `setup`), nunca en la base: `export` devuelve
siempre el número original.

---

## `setup` — guardar la configuración de la campaña

`setup` escribe **toda** la configuración en SQLite y no origina ninguna llamada:
no abre AMI, no toca los leads. Crea la campaña si no existe (así puedes
configurarla antes de importar el CSV) y la actualiza en el sitio si ya existe.
Los flags que no pases conservan el valor guardado.

```bash
goivr setup \
  --campaign promo-enero \
  --trunk PJSIP/troncal_salida \
  --context ivr-marca1 \
  --exten s \
  --cps 5 \
  --max-channels 20 \
  --webhook https://n8n.example.com/webhook/leads \
  --ami-host 10.0.0.10 --ami-port 5038 --ami-user goivr \
  --ami-secret '...'
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña; se crea si no existe (obligatorio) |
| `--trunk` | — | Trunk de salida: `<tecnología>/<peer>`, ej. `PJSIP/troncal_salida`. Obligatorio |
| `--number-prefix` | vacío | Prefijo literal antepuesto al teléfono **solo al marcar**; nunca se escribe en el número guardado |
| `--context` | `ivr-marca1` | Contexto del dialplan donde entra la llamada contestada |
| `--exten` | `s` | Extensión del dialplan |
| `--cps` | `1` | Llamadas por segundo máximas (`0` desactiva el límite) |
| `--max-channels` | `10` | Canales simultáneos máximos |
| `--webhook` | vacío | URL que recibe un POST por cada lead que pulse `1` |
| `--webhook-workers` | `4` | Entregas HTTP en paralelo |
| `--drain-timeout` | `60s` | Espera máxima a los canales activos al apagar |
| `--call-timeout` | `120s` | Cierra como `FAILED` una llamada que no recibe evento final en este tiempo (watchdog) |
| `--batch-size` | `0` → `2 × max-channels` | Leads reclamados de SQLite por consulta |
| `--originator` | vacío | Caller ID presentado (header `CallerID` del `Originate`). Sin él el INVITE sale con el CallerID por defecto de Asterisk (a menudo anónimo) y muchos carriers lo desafían con 401/407: `setup` avisa con un `WARN` |
| `--ami-host` | `127.0.0.1` | Host del manager de Asterisk |
| `--ami-port` | `5038` | Puerto del manager |
| `--ami-user` | `goivr` | Usuario AMI |
| `--ami-secret` | `$GOIVR_AMI_SECRET` | Secreto AMI; se guarda en la base y **nunca se imprime** (`set`/`unset`) |
| `--max-attempts` | `0` | Intentos totales que puede tener un lead; `0` desactiva los reintentos |
| `--retry-outcomes` | `BUSY,NO_ANSWER` | Estados que el arranque de un `run` devuelve a `PENDING` mientras `attempts < max-attempts` |
| `--auto-reset` | `true` | Agotada la cola, recicla a `PENDING` las listas `ACTIVE` y el mismo `run` sigue marcando |
| `--auto-reset-limit` | `0` | Cuántas pasadas de auto-reset puede hacer una ejecución; `0` significa **sin límite** |
| `--dry-run` | `false` | Imprime la configuración que se guardaría y no escribe nada |

### Política de reintentos

`--max-attempts` y `--retry-outcomes` definen cuántas veces se puede volver a
llamar a un lead y en qué estados. Con `0` (el default) nada cambia respecto a
versiones anteriores: un `BUSY` o un `NO_ANSWER` quedan terminados y no se
vuelven a marcar.

Con `--max-attempts 3 --retry-outcomes BUSY,NO_ANSWER`, cada arranque de
`goivr run` devuelve a `PENDING` los leads que estén en esos estados y tengan
`attempts < 3`, junto al `RevertTransientStates` que ya existía. El backoff es
natural: una pasada por ejecución, sin reloj por lead.

```bash
goivr setup --campaign promo --max-attempts 3 --retry-outcomes BUSY,NO_ANSWER
goivr setup --campaign promo --max-attempts 0     # desactivar los reintentos
```

`INTERESTED_1` y `ANSWERED_NO_DTMF` se rechazan como `--retry-outcomes`: son
veredictos sobre el destinatario, no intentos fallidos. Los estados transitorios
(`DIALING`, `RINGING`, `IN_CALL`) también: los escribe solo el correlador.

### Auto-reset

`--auto-reset` (por defecto **on**) resuelve el otro extremo del ciclo: cuando el
`run` se queda sin `PENDING` que reclamar y no tiene ninguna llamada en vuelo, en
vez de terminar devuelve a `PENDING` los leads de las listas `ACTIVE` y sigue
marcando en el mismo proceso. No hay que reiniciar nada.

```bash
goivr setup --campaign promo --auto-reset=false        # terminar al agotar la cola
goivr setup --campaign promo --auto-reset-limit 3      # como mucho 3 reciclados por run
goivr setup --campaign promo --auto-reset-limit 0      # sin límite (default)
```

Qué se recicla y qué no:

- Vuelven a `PENDING` los estados terminados de listas `ACTIVE` (`NO_ANSWER`,
  `BUSY`, `FAILED`…).
- **No** se tocan `INTERESTED_1` (quien ya pulsó `1` no se vuelve a llamar ni
  genera un segundo webhook) ni `ANSWERED_NO_DTMF`, ni los leads de listas
  `PAUSED`/`ARCHIVED`, ni los que ya estaban `PENDING`.
- Con `--max-attempts N` tampoco se reciclan los leads con `attempts >= N`: el
  auto-reset no anula el presupuesto de intentos configurado.
- Si hay algún lead en `DIALING`/`RINGING`/`IN_CALL`, el reciclado se omite en esa
  vuelta en vez de arriesgar una llamada duplicada.
- `attempts`, `last_uniqueid` e `interested_at` quedan como están: son historia.

`--auto-reset-limit` cuenta las pasadas **por ejecución** (no de por vida de la
campaña). Con `0` (el default) no hay tope: un `run` con auto-reset on y límite 0
**sólo termina** con `goivr stop`, `SIGTERM`/Ctrl-C o un error que aborte
(`Originate` rechazado por Asterisk). El número de pasadas queda en
`runs.auto_resets` y `goivr runs show` lo imprime; si la parada fue por el tope,
`stop_reason` lo dice (`auto-reset limit reached (N)`).

```bash
goivr stop --campaign promo      # la forma normal de terminar un run sin límite
goivr runs show --id 12          # cuántos auto-resets hizo esa ejecución
```

Un `setup` que cambie `--auto-reset` o `--auto-reset-limit` mientras el `run`
marca se aplica en caliente, en el siguiente latido, sin reiniciar.

### Precedencia de parámetros

Todo se persiste en la fila de la campaña: no hay parámetros "de ejecución" que
haya que repetir. Un cambio puntual es un `setup` nuevo sobre la misma campaña:

```bash
goivr setup --campaign promo-enero --cps 8
```

> **El secreto en la base.** `ami_secret` se guarda en texto plano dentro del
> fichero SQLite. Mantén el fichero en `0600` y limita quién lo puede leer; el
> comando solo imprime `set` o `unset`, nunca el valor. Si la columna está vacía,
> `run` cae a `$GOIVR_AMI_SECRET` para no romper unidades `systemd` ya
> desplegadas.

### Migración de bases antiguas

Al abrir una base creada con la versión anterior (esquema v1), `init`, `run` y el
resto de comandos ejecutan `ALTER TABLE campaigns ADD COLUMN ...` para las
columnas que falten, sin tocar los leads, `call_logs` ni `webhook_queue`. Mientras
no ejecutes `setup` sobre esas campañas heredadas, `run` las rechaza pidiendo la
configuración.

## `run` — lanzar la campaña

`run` **solo** acepta `--campaign` y `--yes`: el resto de la configuración sale de
la base. Antes de originar nada imprime la configuración guardada, los contadores
de la campaña y el canal que enviaría para un lead real, y pide confirmación:

```bash
goivr run --campaign promo-enero
#   trunk:           PJSIP/troncal_salida
#   cps:             5.00
#   max-channels:    20
#   ...
#   ami secret:      set
#   active lists:    1: 2026-06-01 (id 7)
#   channel sample: 600111222 -> PJSIP/troncal_salida/600111222
# start dialing? [y/N]:
```

`run` marca los leads `PENDING` de **todas** las listas `ACTIVE` de la campaña,
mezclados en el mismo pool de CPS y canales. Si la campaña no tiene ninguna lista
`ACTIVE` se niega a arrancar. Cuando quedan leads `PENDING` en listas pausadas o
archivadas, el resumen lo dice (`parked pending: N lead(s) …`): son leads que
este `run` no va a marcar, y sin esa línea el `PENDING` que sigue mostrando
`status` parece un cuelgue.

Escribe `y` (o `yes`, en cualquier capitalización) para arrancar; cualquier otra
respuesta cancela sin marcar. Con `--yes` se salta el prompt, que es lo que
necesita una unidad `systemd` o un `cron`. Si `stdin` no es interactivo y no
pasaste `--yes`, el comando falla con un mensaje explícito en lugar de abortar en
silencio.

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña (obligatorio) |
| `--yes` | `false` | No pedir confirmación (para `systemd`/`cron`) |
| `--allow-duplicate-run` | `false` | Arranca aunque otro `run` esté marcando la misma campaña. Duplica llamadas: el tope de `--max-channels` sigue siendo por proceso |

`run` rechaza una campaña sin configurar (`trunk` vacío) o sin secreto AMI (ni en
la base ni en `$GOIVR_AMI_SECRET`) con un mensaje que remite a `setup`.

### Un solo `run` por campaña

Si otro proceso está marcando esa campaña (latido fresco en `run_state`, menos de
15 s), `run` **se niega a arrancar** con un error que nombra el `PID` y sugiere
`goivr stop --campaign <campaña>`. No es una precaución cosmética: el semáforo de
canales vive dentro de cada proceso, así que dos `run` sobre la misma campaña
marcan el mismo lead dos veces y pueden llegar a `2 × --max-channels` canales
reales.

`--allow-duplicate-run` es la escapatoria, bajo tu responsabilidad. Con ese flag
el arranque sigue, avisa por stderr y solo revierte a `PENDING` los leads con más
de 15 s de inactividad, así que las llamadas vivas del otro proceso no se
reabren. Aun así el tope de canales sigue siendo por proceso.

Campañas **distintas** en paralelo sí son seguras: la base se abre en WAL con
`busy_timeout=5000` y `_txlock=immediate`, los claims (`ClaimPendingLeads`,
`ClaimDueWebhooks`) son atómicos entre procesos, y el reseteo de webhooks y la
reversión de transitorios están acotados por campaña.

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

Comprueba la traducción sin gastar llamadas. El resumen de `run` ya incluye el
canal de ejemplo, así que basta con cancelar el prompt:

```bash
goivr setup --campaign promo-enero --trunk SIP/Concentratrunk3 --number-prefix 69 --dry-run
goivr run --campaign promo-enero
#   trunk:          SIP/Concentratrunk3
#   number-prefix:  69
#   ...
# channel sample: 5551234567 -> SIP/Concentratrunk3/695551234567
# start dialing? [y/N]: n
```

`setup --dry-run` no escribe nada y el resumen de `run` no abre AMI hasta que
confirmas: es la comprobación previa recomendada antes de la primera llamada real.

### Comportamiento durante la ejecución

- **Reversión de transitorios**: al arrancar, los leads que quedaron en
  `DIALING`/`RINGING`/`IN_CALL` (por un `kill -9` o un corte) vuelven a `PENDING`.
  Solo se revierten los que llevan más de 15 s sin tocar, para no reabrir una
  llamada que otro proceso tiene viva ahora mismo.
- **Reanudación de webhooks**: los jobs en `SENDING` **de esa campaña** vuelven a
  `PENDING` para reintentarse. Los de otras campañas no se tocan.
- **Recarga en caliente**: si ejecutas `goivr setup` sobre una campaña que está
  marcando, el `run` relee la fila en su siguiente latido (≤5 s) y aplica lo
  recargable: `--trunk`, `--context`, `--exten`, `--number-prefix`,
  `--originator`, `--cps`, `--max-channels`, `--batch-size`, `--call-timeout`,
  `--drain-timeout` y `--webhook`. Lo aplicado se registra con
  `--log-level info`. **Requieren reiniciar el `run`**: `--ami-host`,
  `--ami-port`, `--ami-user`, `--ami-secret` y `--webhook-workers`, porque el
  cliente AMI y el pool de webhooks se dimensionan al construir el proceso.
  Bajar `--max-channels` no corta llamadas en vuelo: dejan de admitirse nuevas
  hasta que la ocupación baje del nuevo tope.
- **Pausa sin AMI**: mientras no haya sesión AMI, el dialer **no reclama** leads;
  quedan `PENDING` y se retoman al reconectar.
- **Progreso**: cada `15s` se emite una línea de log con `originated`, `in_flight`,
  `interested` y `completed` (visible con `--log-level info`; con el nivel por
  defecto el run en marcha no imprime nada).
- **Parada externa**: la tabla `stop_request` es el canal de parada. `run` la
  consulta cada 2 s y, si hay una marca posterior a su arranque, se apaga como si
  recibiera `SIGTERM`; la marca se borra al consumirla, así que nunca detiene a un
  `run` posterior.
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

`SIGINT`/`SIGTERM` (Ctrl-C) o un `goivr stop` desde otro proceso ejecutan, en
orden:

1. deja de originar llamadas nuevas;
2. espera hasta `--drain-timeout` a que cierren los canales activos (los que sigan
   abiertos se persisten como `FAILED` con causa `shutdown`);
3. entrega los webhooks pendientes durante un máximo de 30 s;
4. consume la marca de parada, cierra la base y sale con código 0. El resumen final
   (`total`, `pending`, `pressed1`, `no_answer`, `busy`, `failed`) solo se imprime
   con `--debug`; `goivr status` da las mismas cifras siempre.

---

## `stop` — detener un `run` en marcha desde fuera

```bash
goivr stop --campaign promo-enero        # una campaña
goivr stop                               # toda campaña con run vivo
goivr stop --campaign promo --dry-run    # ver qué se pararía, sin escribir
```

No usa señales: escribe la marca de parada en SQLite (tabla `stop_request`) y el
`run` la obedece en su siguiente sondeo (2 s), así que funciona igual dentro de un
`screen`, en segundo plano, en otra sesión o en otro contenedor con la misma base.

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña; sin él, toda campaña con `run` vivo |
| `--timeout` | `90s` | Espera máxima a que el latido desaparezca (por encima del `--drain-timeout` de 60 s) |
| `--dry-run` | `false` | Lista los PIDs objetivo sin escribir la marca |

Los objetivos se descubren con `run_state`, el mismo latido que lee `status`: una
fila con latido caducado pertenece a un proceso muerto y se ignora. El comando
informa de los PIDs que salieron y de los que seguían drenando al vencer el
timeout, y nunca escala a `SIGKILL`.

---

## `status` — progreso y canales vivos

```bash
goivr status --campaign promo-enero
# GOIVR MONITOR │ promo-enero (id: 1) │ Created: 09:00:00Z │ Sampled: 12:00:00Z
# Config: CPS=5.0 (obs: 4.9) │ MaxCh=100 │ Batch=200 │ Timeout=2m0s │ PID=4242 (up 12m3s)
#
# PROGRESS  [████████████████████░░░░░░░░░░░░░░░░░░░] 52.0%  (1,040 / 2,000 finalized │ ETA ~15m 52s)
#
# LIVE PIPELINE (260 active claims)
#   Channels: [███████████████████████████████████████] 100/100 (100.0%)   Queue waiting channel: 160
#   Ringing:  60   │  In IVR (Answered): 40
#   Queue ahead of the semaphore: 160 claims vs 100 channels (normal: the batch is claimed first)
#
# OUTCOMES (Finalized: 1,040)                       HEALTH & RATES (Last 5m: 300)
#   [★] Pressed 1:       15 (11.1% ans / 0.8% tot)  ASR (Answer Rate):   13.0%
#   [·] Answered (no 1): 120 (6.0%)                 Conversion (of ans): 11.1%
#   [·] No Answer:       20 (1.0%)                  Observed CPS:        4.90 / 5.00
#   [·] Busy:            5 (0.2%)                   Webhooks Queued:     0
#   [!] Failed:          900 (86.5% fin)            Webhooks Dead:       2
#   Top Causes: Call rejected(66.7%) Normal Congestion(22.2%) (none)(11.1%)
```

La cabecera son dos líneas: identidad de la campaña y su configuración efectiva
más el `PID` del proceso que está marcando (con su antigüedad). Si no hay ningún
`run` vivo, la segunda línea lo dice (`PID=— (no live run)` o cuántos latidos
`stale` quedaron).

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña (obligatorio) |
| `--watch` | `false` | Redibuja el panel hasta Ctrl-C, como `top` |
| `--interval` | `5s` | Periodo de refresco de `--watch` |

No necesita AMI: es un snapshot de SQLite, seguro de ejecutar mientras `run`
trabaja sobre la misma base.

### Los cinco bloques

| Bloque | Qué responde |
| --- | --- |
| `PROGRESS` | cuánto lleva terminado (`finalized/total`), porcentaje y ETA |
| `LIVE PIPELINE` | qué está pasando **ahora**: canales ocupados, cola y estados transitorios |
| `OUTCOMES` | qué ha terminado ya, con su ratio sobre el total y sobre lo finalizado |
| `HEALTH & RATES` | ASR, conversión real, CPS observado vs configurado, webhooks |
| `⚠` | solo aparece cuando algún contador engaña (ver más abajo) |

`finalized` se deriva de la tabla `leads` (`Total - Pending - InProgress`), no es
una columna nueva: equivale a interesados + contestados + no contesta + ocupado +
fallidos.

### Ratios: ASR y conversión real

Dos denominadores distintos, porque el total de la lista engaña:

| Métrica | Fórmula | Para qué sirve |
| --- | --- | --- |
| **ASR** (Answer Seizure Ratio) | `(pressed 1 + answered sin 1) / finalized` | calidad de la ruta y del trunk: cuántos intentos terminados fueron contestados |
| **Conversión real** | `pressed 1 / (pressed 1 + answered sin 1)` | calidad del audio y del listado: cuántos de los que contestaron pulsaron `1` |
| Conversión global | `pressed 1 / finalized` | la cifra "de folleto"; siempre parece pequeña porque incluye no contesta y ocupados |

En una campaña de 20 000 leads, `pressed 1 = 20` es un 0.1% del total y sin
embargo un 0.35% de las 5 739 contestadas: por eso el bloque `OUTCOMES` muestra
los dos ratios en la misma línea y `pressed 1` va primero.

### Top Causes: lista sucia o troncal saturada

`Top Causes` agrupa `call_logs.hangup_cause` de toda la campaña (las tres más
frecuentes, con su porcentaje sobre los fallidos) y es la línea que decide qué
arreglar:

| Patrón | Lectura | Acción |
| --- | --- | --- |
| domina `Unallocated number` / `No route to destination` (CAUSE 1/3) | la lista está sucia: números inexistentes o mal formados | limpiar el CSV; revisar `--number-prefix` |
| domina `Normal Congestion` (CAUSE 34) | el trunk está saturado o el carrier rechaza por capacidad | bajar `--cps`/`--max-channels`, revisar el peer |
| domina `Call rejected` (CAUSE 21) | el carrier rechaza la llamada: bloqueo, política o From no autorizado | revisar `--originator` y el acuerdo con el carrier |
| domina `(none)` | cierres sin `Hangup` en Asterisk: `Originate` rechazado o watchdog | buscar `call expired without a final AMI event` en el log |

El ranking se recalcula como mucho cada 30 s (o cuando cambia el contador de
fallidos), no en cada refresco: un `GROUP BY` sobre 20 000 intentos a 5 s no
aportaría información nueva.

### ETA

El tiempo restante se extrapola con el ritmo de finalización: en `--watch` con el
delta de `finalized` entre dos refrescos (lo más fiel, porque incluye los cierres
que no generan fila en `call_logs`), y en modo one-shot con los intentos
terminados en los últimos 5 minutos según `call_logs`. Sin tasa calculable
imprime `ETA unknown`; con `pending = 0`, `done`.

### `in progress` no son llamadas

Los tres estados transitorios significan cosas distintas:

| Estado | Qué demuestra | ¿Es un canal? |
| --- | --- | --- |
| `DIALING` | el lead se reclamó de SQLite en un lote | **No necesariamente** |
| `RINGING` | Asterisk creó el canal y está sonando | Sí |
| `IN_CALL` | el destinatario contestó | Sí |

El dialer reclama `--batch-size` leads de golpe (200 por defecto, 2 ×
`--max-channels`) y los marca `DIALING` en una sola transacción, **antes** de
pasarlos por el semáforo de canales. Por eso `DIALING` puede duplicar
`--max-channels` sin que exista una sola llamada de más. La verdad de canales
vivos es `RINGING + IN_CALL`, que es lo que mide la barra de `LIVE PIPELINE`
(`Channels: [████] 100/100`), y `Queue waiting channel` es el `DIALING` que aún
no tiene canal.

`--max-channels` es **por proceso**: dos `run` sobre la misma campaña permiten el
doble de canales reales. La cabecera lo delata (`PID=… +1 more (!)`) y la línea
`⚠` lo dice explícitamente con el total de canales posible.

### `--watch` y las métricas en vivo

`--watch` refresca la vista cada `--interval` (5 s por defecto) y añade los
contadores que solo existen **dentro** del proceso `run`, publicados en la tabla
`run_state` cada 5 s:

| Dato | Origen | Significado |
| --- | --- | --- |
| `Channels` | semáforo del dialer | canales ocupados ahora mismo |
| `In IVR (Answered)` | correlador AMI | llamadas contestadas en curso |
| `PID (up …)` | `run_state` | proceso que marca y desde cuándo |
| `cps obs` / `Observed CPS` | Δ`originated`/Δt entre refrescos | ritmo real de marcación |
| `HEALTH & RATES (Last 5m)` | `call_logs` | intentos **terminados** en la ventana |

Un latido con más de 15 s de antigüedad se presenta como `stale heartbeat`: el
proceso murió sin cerrar y su fila la limpia el siguiente `run`.

En una terminal el panel se redibuja **en el sitio** (el cursor vuelve al origen
y cada línea se borra antes de escribirse, así que la cabecera no se repite ni el
fotograma anterior deja restos cuando encoge). Si la salida no es una terminal
—`> status.log`, un pipe, CI o `TERM=dumb`— no se emite ni un solo carácter de
control: `--watch` escribe **una línea compacta por muestra** y el panel completo
una sola vez, al salir:

```
2026-01-20T12:09:55Z campaign=promo-enero finalized=1,040/2,000 live=100/100 cps=4.90 asr=13.0% eta=15m 52s
```

`webhooks queued` y `webhooks dead` cuentan la tabla `webhook_queue` **completa**,
no filtrada por campaña; en un despliegue con una sola campaña activa coinciden.
Para ver la cola separada por campaña usa `goivr campaigns`.

---

## `campaigns` — todas las campañas

```bash
goivr campaigns
# ID  NAME         STATUS    CREATED              CONFIGURED  LEADS  PENDING  ...  CALLS  HOOKS  LAST_RUN
# 1   promo-enero  ACTIVE    2026-01-15 09:00:00  yes         1200   834      ...  1200   0      2026-01-15 09:05:00 COMPLETED
# 2   promo-feb    ARCHIVED  2026-02-01 10:00:00  yes         800    800      ...  0      0      -
```

Es la vista multi-campaña: los contadores de `status` más `CALLS` (filas de
`call_logs`), `HOOKS` (webhooks pendientes + muertos de esa campaña),
`STATUS` (ciclo de vida) y `LAST_RUN` (inicio y estado de la última ejecución).
Sin flags. Sobre una base vacía imprime un recordatorio del `import --create`.

| Columna | Contenido |
| --- | --- |
| `STATUS` | `ACTIVE` o `ARCHIVED` |
| `LEADS` | Total de leads de la campaña |
| `PENDING` … `FAILED` | Un contador por estado del lead |
| `CALLS` | Intentos de llamada registrados en `call_logs` |
| `HOOKS` | Filas de `webhook_queue` pendientes + muertas |
| `LAST_RUN` | Inicio de la última fila de `runs` y su estado, o `-` si nunca corrió |

### `campaigns create`

```bash
goivr campaigns create --campaign promo
# campaign promo (id 3) created; configure it with `goivr setup --campaign promo`
```

Crea la fila de la campaña con los valores por defecto del esquema y nada más:
`CONFIGURED` sigue en `no` y un `run` se negará a arrancar hasta que `setup`
guarde troncal, CPS, webhook y AMI. Es el paso previo a `setup` cuando quieres
una campaña que aparezca en `campaigns` antes de tener su CSV.

Falla si la campaña ya existe, remitiendo a `setup`, para que repetir el comando
no parezca haber cambiado nada.

### `campaigns delete`

```bash
goivr campaigns delete --campaign promo --dry-run
# dry run: campaign=promo (id 3)
# lists removed:      2
# leads removed:      2000 (pending 34, interested 41)
# call_logs kept:     1200
# webhooks kept:      2 pending
#
# refused without --force: the campaign has 41 INTERESTED_1 lead(s)
```

Borra la campaña con sus listas y leads. **No** borra el historial: desde el
esquema v6 `call_logs` y `webhook_queue` no tienen clave ajena a `campaigns` y
guardan `campaign_name` como copia, así que `calls`, `lookup` y
`export --since` siguen mostrando esas llamadas con el nombre de la campaña
borrada, y los webhooks pendientes se siguen entregando.

Dos guardas lo protegen:

- Un `run` vivo (latido fresco en `run_state`) rechaza el borrado: para primero
  con `goivr stop --campaign <name>`.
- Una campaña con leads `INTERESTED_1` se rechaza salvo `--force`, por las
  mismas razones que `lists delete`: son las filas de
  `export --only-interested`.

### `campaigns rename`

```bash
goivr campaigns rename --campaign promo --to promo-enero
# campaign promo (id 1) renamed to promo-enero
```

Cambia solo el nombre. Las listas y los leads cuelgan del `id`, así que siguen
siendo suyos. `call_logs` y `webhook_queue` **no** se reescriben: conservan la
copia de `campaign_name` con la que se escribieron, mientras que los informes
muestran el nombre actual de la campaña viva a la que pertenece la fila (y la
copia solo se ve cuando la campaña ya no existe). Falla si el destino ya existe,
en vez de fusionar dos campañas.

### `campaigns clone`

```bash
goivr campaigns clone --campaign promo --to promo-verano --dry-run
goivr campaigns clone --campaign promo --to promo-verano
# campaign promo-verano (id 4) cloned from promo (id 1)
```

Copia la **configuración** (troncal, contexto, extensión, CPS, canales, prefijo,
caller id, timeouts, webhook, AMI y política de reintentos) en una campaña nueva
y vacía. No copia listas, ni leads, ni historial: la clon nace en `ACTIVE` y hay
que importarle su CSV. El secreto AMI viaja con la copia, así que la clon puede
marcar de inmediato; mantén la base en `0600`.

### `campaigns archive` / `campaigns activate`

```bash
goivr campaigns archive --campaign promo-enero --dry-run
goivr campaigns archive --campaign promo-enero
# campaign promo-enero (id 1) ACTIVE -> ARCHIVED
```

`ARCHIVED` conserva todo (listas, leads, `call_logs`, `webhook_queue`) y solo
retira la campaña de servicio: `run` e `import` la rechazan con un mensaje que
nombra `campaigns activate`, y los comandos de lectura siguen funcionando. Con un
`run` vivo el archivado se rechaza: para primero. `activate` deshace el cambio.

---

## `lists` — las listas de una campaña

```bash
goivr lists --campaign promo
# ID  CAMPAIGN  LIST        STATUS  LEADS  PENDING  INTERESTED  CALLS  CREATED              SOURCE
# 1   promo     promo       PAUSED  1200   34       41          1200   2026-05-31 09:00:00  mayo.csv
# 7   promo     2026-06-01  ACTIVE  900    900      0           0      2026-06-01 08:00:00  junio/lunes.csv
```

Es la vista de dos niveles: la campaña guarda la configuración y cada lista su
carga de leads. Sin `--campaign` imprime las listas de todas las campañas. El
`status` decide qué se marca: solo `ACTIVE` es elegible.

| Subcomando | Qué hace |
| --- | --- |
| `lists create` | Crea una lista `ACTIVE` vacía (`--list`, `--source`) |
| `lists pause` | Pasa la lista a `PAUSED`: deja de marcarse, se puede reanudar |
| `lists activate` | Vuelve a `ACTIVE` una lista pausada o archivada |
| `lists archive` | Pasa la lista a `ARCHIVED`: se conserva, no se marca nunca más |
| `lists delete` | Borra la lista **y sus leads**; conserva `call_logs` y los webhooks. La lista pasa antes a `DELETING`, visible mientras dura el borrado |

`pause`, `activate` y `archive` comparten los mismos selectores:

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña (obligatorio) |
| `--list` | — | Lista concreta (nombre o id dentro de la campaña) |
| `--all` | `false` | Todas las listas de la campaña |
| `--all-but-last` | `false` | Todas menos la más reciente |
| `--dry-run` | `false` | Imprime los cambios sin escribir |

El comando diario es:

```bash
goivr import --campaign promo --list 2026-06-01 --create-list --file junio/lunes.csv
goivr lists pause --campaign promo --all-but-last --dry-run   # revisar
goivr lists pause --campaign promo --all-but-last             # retirar ayer
```

Pausar una lista mientras un `run` está marcando surte efecto en la siguiente
reclamación de lote: las llamadas ya establecidas terminan con normalidad y no
se cogen leads nuevos de esa lista. No hay que reiniciar nada.

`pause`, `activate` y `archive` son un cambio de estado inmediato: leen solo las
cabeceras de `lists` (sin contar leads ni llamadas) y escriben todo el lote en
una sola transacción, así que no tardan lo que tarda el dashboard de `goivr
lists` y no se quedan esperando al escritor del dialer lista por lista. Como el
lote es todo-o-nada, una lista en `DELETING` aborta el cambio completo sin dejar
las anteriores a medias.

### `lists delete`

```
goivr lists delete --campaign promo --list 2026-05-31 --dry-run
# dry run: campaign=promo (id 1) list=2026-05-31 (id 1), status PAUSED
# leads removed:      1200 (pending 34, interested 41)
# call_logs kept:     1200
# webhooks kept:      2 pending
#
# refused without --force: the list has 41 INTERESTED_1 lead(s)
```

Borra la lista y, por `ON DELETE CASCADE`, sus leads. **No** borra el historial:
`call_logs` y `webhook_queue` guardan teléfono, nombre y lista dentro de la
propia fila y no tienen clave ajena a `leads`, así que las llamadas siguen
consultables (`calls`, `lookup`, `export --since`) y los webhooks pendientes de
sus interesados se siguen entregando.

Una lista con leads `INTERESTED_1` se rechaza salvo `--force`, porque esas filas
son las que imprime `export --only-interested`; para una lista que ya trabajó,
`lists archive` suele ser la respuesta correcta.

---

## `leads` — listado de leads

```bash
goivr leads --campaign promo-enero --limit 5
# ID  PHONE        NAME       LIST         STATE  ATTEMPTS  INTERESTED_AT  UPDATED              UNIQUEID
# 1   +34600111222 Ana López  2026-06-01   BUSY   1                             2026-01-15 09:30:12  1699999999.42
# 2   600111444    Carol      promo-enero  PENDING 0                            2026-01-15 09:00:00
#
# 2 lead(s)
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña (obligatorio) |
| `--list` | todas | Limita a una lista de la campaña (nombre o id) |
| `--state` | todos | Filtra por estado; repetible o separado por comas (`--state BUSY,FAILED`) |
| `--phone` | vacío | Coincidencia **parcial** sobre el número normalizado |
| `--limit` | `50` | Número máximo de filas |

`--phone 600 111 222` se normaliza a `600111222` y encuentra `+34600111222`, igual
que el importador. Para el historial completo de un número usa `lookup`.

---

## `calls` — historial de intentos

```bash
goivr calls --phone 600111222
# phone: 600111222
# STARTED              CAMPAIGN     PHONE        OUTCOME  CAUSE              DURATION  UNIQUEID
# 2026-01-15 09:30:12  promo-enero  +34600111222 BUSY     User busy          0s        1699999999.42
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | todas | Limita el listado a una campaña |
| `--phone` | vacío | Coincidencia parcial; repetible para auditar varios números |
| `--outcome` | vacío | Filtra por resultado (`BUSY`, `NO_ANSWER`, `INTERESTED_1`, `ORIGINATE_REJECTED`, …) |
| `--since` | vacío | Solo llamadas iniciadas en o después de `YYYY-MM-DD` o RFC3339 |
| `--limit` | `100` | Número máximo de filas |

`call_logs` es append-only: **ningún** comando lo borra, así que aquí sigue
apareciendo lo que pasó con un número aunque su lead se haya devuelto a
`PENDING` con `reset` o `set-state`.

---

## `lookup` — auditoría de un número

```bash
goivr lookup --phone 600111222
# == phone 600111222 ==
# LEAD_ID  CAMPAIGN     NAME       STATE  ATTEMPTS  INTERESTED_AT        UNIQUEID
# 7        promo-enero  Ana López  BUSY   2                              1699999999.42
#
# calls: 2
# ...
# webhooks: 0
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--phone` | — | Número a auditar (obligatorio); repetible |
| `--campaign` | todas | Limita el informe a una campaña |
| `--list` | todas | Limita el informe a una lista de `--campaign` |
| `--limit` | `50` | Filas máximas por sección (`call_logs` y `webhook_queue`) |

Imprime tres secciones por número: la ficha del lead (una fila por lista), sus
intentos en `call_logs` y sus filas de `webhook_queue`. Es la respuesta a "¿qué
pasó con este número?" sin abrir SQLite a mano.

Las secciones `calls` y `webhooks` leen el teléfono, el nombre y la lista
guardados dentro de cada fila, no un `JOIN` con `leads`: siguen respondiendo
aunque la lista se haya borrado con `lists delete`.

---

## `reset` — volver a marcar desde cero

```bash
goivr reset --campaign promo-enero --dry-run
# dry run: campaign=promo-enero (id 1)
#
# STATE  LEADS  ACTION
# BUSY   15     would go to PENDING
# ...
# leads moved: 350
# leads kept:  41
# preserved:   call_logs=1200 webhooks_pending=0 webhooks_dead=0
#
# nothing written (--dry-run)

goivr reset --campaign promo-enero        # aplicar
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña (obligatorio) |
| `--list` | todas | Limita el reset a una lista de la campaña |
| `--include-interested` | `false` | Reinicia también los leads `INTERESTED_1` |
| `--state` | todos menos `PENDING`/`INTERESTED_1` | Limita el reset a esos estados |
| `--force` | `false` | Continúa aunque haya leads `DIALING/RINGING/IN_CALL` |
| `--dry-run` | `false` | Imprime el desglose sin escribir nada |

Lo que **sí** cambia: `leads.state` y `leads.updated_at`.

Lo que **no** cambia:

- `attempts`, `last_uniqueid` e `interested_at` se conservan. `attempts` seguirá
  creciendo entre reinicios, así que refleja el total acumulado de la campaña.
- `call_logs` y `webhook_queue` no se tocan nunca: el histórico de la corrida
  anterior sobrevive al reset. Un lead que vuelva a pulsar `1` después de un
  reset generará una fila **nueva** de webhook, y `lookup` mostrará las dos.

**Guarda anti-doble-marcado:** si la campaña tiene leads en
`DIALING/RINGING/IN_CALL`, un `goivr run` puede estar activo y sostenerlos en
memoria; devolverlos a `PENDING` provocaría marcarlos (y enviar sus webhooks) dos
veces. El comando se niega con un mensaje que pide parar el `run` primero, y solo
`--force` lo salta. No hay confirmación interactiva: el comando nunca pregunta.

---

## `set-state` — cambiar un lead concreto

```bash
goivr set-state --campaign promo-enero --phone 600111222 --state PENDING
goivr set-state --lead-id 42 --state NO_ANSWER --dry-run
# dry run: lead 42 (+34600111222) BUSY -> NO_ANSWER (nothing written)
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña (obligatorio con `--phone`) |
| `--phone` | vacío | Número **exacto** del lead (o `--lead-id`) |
| `--lead-id` | vacío | ID numérico del lead, inmune a ambigüedades |
| `--state` | — | Estado destino (obligatorio) |
| `--dry-run` | `false` | Imprime el cambio antes/después sin escribir |

`--phone` exige una única coincidencia: un match parcial sería una escritura
ambigua, así que usa `--lead-id` cuando el número aparezca repetido. Los estados
transitorios (`DIALING`, `RINGING`, `IN_CALL`) **no** se pueden asignar a mano: los
escribe solo el correlador AMI, que es quien sabe si el canal sigue vivo. Si el
lead ya está en el estado pedido, el comando no escribe nada.

---

## `export` — resultados e histórico a CSV

```bash
goivr export --campaign promo-enero --out resultados.csv
goivr export --campaign promo-enero --only-interested --out interesados.csv
# 41 rows written to interesados.csv

# Histórico de llamadas por fecha, cruzando todas las campañas:
goivr export --since 2026-06-01 --until 2026-06-01 --out llamadas_junio1.csv
# 200000 rows written to llamadas_junio1.csv
```

Dos modos según los flags: sin `--since`/`--until` exporta los leads de una
campaña (`--campaign` obligatorio); con ellos exporta el histórico de
`call_logs`, donde `--campaign` pasa a ser opcional (sin ella, todas las
campañas).

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña (obligatorio sin fechas, opcional con ellas) |
| `--list` | todas | Limita el volcado a una lista de `--campaign` (necesita `--campaign`) |
| `--out` | — | CSV de destino (obligatorio; se sobrescribe) |
| `--only-interested` | `false` | Solo leads en estado `INTERESTED_1` (modo leads) |
| `--since` | — | Cambia a modo histórico: llamadas iniciadas en esta fecha o después (`YYYY-MM-DD` o RFC3339) |
| `--until` | — | Llamadas iniciadas antes de esta fecha; un día pelado significa su medianoche siguiente, exclusivo |

### Formato del CSV de exportación

```csv
phone,name,state,attempts,interested_at,last_uniqueid,list
+34600111222,Ana López,INTERESTED_1,1,2026-01-15T09:30:12Z,1699999999.42,2026-06-01
600111444,Carol,PENDING,0,,,promo-enero
```

| Columna | Contenido |
| --- | --- |
| `phone` | Teléfono importado, sin prefijos de ruta |
| `name` | Nombre de la segunda columna del CSV de entrada (vacío si no había) |
| `state` | Estado del lead (ver [arquitectura.md](arquitectura.md#estados-del-lead)) |
| `attempts` | Número de intentos finalizados |
| `interested_at` | Timestamp RFC3339 del momento en que pulsó `1` (vacío si no) |
| `last_uniqueid` | Último `Uniqueid` de Asterisk asociado al lead |
| `list` | Lista a la que pertenece el lead (nombre) |

### Modo por fecha: histórico de `call_logs`

```bash
# Ayer completo, todas las campañas (receta para un cron):
goivr export --since $(date -d yesterday +%F) --until $(date -d yesterday +%F) --out ayer.csv

# Un día con frontera local (México, UTC-6):
goivr export --since 2026-06-01T06:00:00Z --until 2026-06-02T06:00:00Z --out mx_junio1.csv
```

Con `--since` (y opcionalmente `--until`) el comando exporta cada intento de
llamada registrado en `call_logs` dentro de la ventana, sin límite de filas y
en orden cronológico de inserción. Un `YYYY-MM-DD` pelado significa su día UTC
completo (`--since` → `T00:00:00Z`, `--until` → medianoche del día siguiente,
exclusivo), así que la misma fecha en ambos flags exporta ese día entero; un
timestamp RFC3339 da una ventana exacta. `--campaign` es opcional en este
modo: sin ella se cruzan todas las campañas, y la consulta es un escaneo
completo de `call_logs` (segundos con cientos de miles de filas).
`--only-interested` no aplica a filas de llamada y da error si se combina con
fechas.

### Formato del CSV de llamadas

```csv
id,campaign,campaign_id,list,list_id,lead_id,phone,name,action_id,uniqueid,outcome,hangup_cause,started_at,finished_at,duration_s
3,marca1-2026-06-01,1,2026-06-01,7,1,5527781448,Ana,act-42,1780318924.47,INTERESTED_1,Normal Clearing,2026-06-01T09:02:07Z,2026-06-01T09:02:47Z,40
```

| Columna | Contenido |
| --- | --- |
| `id` | Identificador de la fila en `call_logs`; el CSV va en este orden |
| `campaign` / `campaign_id` | Nombre e id de la campaña que originó la llamada |
| `list` / `list_id` | Lista de la que salió el número (vacía si la lista se borró) |
| `lead_id` | Identificador del lead en `leads`, informativo: el lead puede ya no existir |
| `phone` / `name` | Teléfono y nombre guardados en la propia fila del log (no un JOIN) |
| `action_id` / `uniqueid` | Identificadores del intento: ActionID de AMI y `Uniqueid` de Asterisk |
| `outcome` | Estado final del intento (`INTERESTED_1`, `ANSWERED_NO_DTMF`, `NO_ANSWER`, `BUSY`, `FAILED`) |
| `hangup_cause` | Causa de Asterisk (`Cause-txt`), vacía si no hubo Hangup |
| `started_at` / `finished_at` | Inicio y fin del intento, RFC3339 UTC |
| `duration_s` | `finished_at - started_at` en segundos enteros, vacía si falta un extremo |

`duration_s` es la señal que distingue un buzón corto de un humano que
escuchó el IVR, el mismo criterio que un análisis externo aplica sobre un
registro histórico de llamadas.

---

## `runs` — historial de ejecuciones

```bash
goivr runs
# ID  CAMPAIGN  STATUS     STARTED              DURATION  ORIGINATED  PRESSED1  COMPLETED  REASON
# 2   promo     RUNNING    2026-06-01 12:00:00  12m3s     1204        41        1204
# 1   promo     COMPLETED  2026-06-01 09:00:00  1h2m0s    1200        38        1200       none
```

Cada `goivr run` abre una fila en `runs` antes de marcar y la cierra al salir,
con los contadores que publicó el dialer. `run_state` sigue siendo el latido de
5 s que leen `status --watch` y la TUI; `runs` es su gemelo durable, así que la
historia sobrevive al proceso.

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | todas | ID o nombre de campaña |
| `--status` | cualquiera | `RUNNING`, `COMPLETED`, `STOPPED`, `FAILED` o `CRASHED` |
| `--limit` | `20` | Número máximo de filas |

El estado de una fila abierta es **derivado**, no escrito: si su
`heartbeat_at` tiene más de 15 s, el proceso murió y se muestra `CRASHED`. El
siguiente `run` de esa campaña la cierra definitivamente.

### `runs show`

```bash
goivr runs show --id 12
# run 12: campaign promo (id 1)
#   status:      STOPPED
#   pid:         4242
#   started:     2026-06-01 12:00:00
#   duration:    12m3s
#   originated:  1204
#   pressed 1:   41
#   completed:   1204
#   reason:      stop requested (operador)
#
# calls in this window: 1204
```

Imprime la ejecución completa y cuenta las filas de `call_logs` de esa campaña
iniciadas dentro de su ventana temporal (inicio → fin, o ahora si sigue abierta).
Es la forma de responder «qué produjo esa ejecución concreta» sin escribir SQL.

---

## `webhooks` — la cola de entrega

```bash
goivr webhooks --campaign promo --state DEAD --limit 50
# ID  CAMPAIGN  PHONE        STATE  ATTEMPTS  NEXT_ATTEMPT  CREATED              LAST_ERROR
# 7   promo     600111222    DEAD   5                       2026-06-01 09:02:11  Post ...: connection refused
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | todas | ID o nombre de campaña |
| `--state` | `PENDING,SENDING,DEAD` | Repetible o separado por comas; añade `SENT` para el histórico entregado |
| `--phone` | vacío | Coincidencia parcial de teléfono |
| `--limit` | `50` | Número máximo de filas |

### `webhooks retry`

```bash
goivr webhooks retry --campaign promo --dry-run
# dry run: 3 job(s) selected, 3 DEAD, 0 left untouched
goivr webhooks retry --campaign promo
goivr webhooks retry --id 42 --id 43
```

Devuelve los jobs `DEAD` a `PENDING`, con `attempts = 0` y `next_attempt_at` en
el instante actual. La selección es **siempre explícita** (`--campaign` o
`--id`): no hay bandera de «reintentar todo», porque reenviar una cola de
producción entera no debe poder dispararse con un error de tecleo. Los jobs en
cualquier otro estado se cuentan y se dejan quietos. `last_error` se conserva.

### `webhooks flush`

```bash
goivr webhooks flush --campaign promo --timeout 60s
goivr webhooks flush --all-campaigns
# reset 2 job(s) left in SENDING by a crashed process
# delivered=3 failed=0 dead=0
# queue: pending 3 -> 0, dead 4 -> 1
```

Arranca el mismo dispatcher que `goivr run` usa, sin dialer: es el compañero de
`retry`, porque recuperar un job `DEAD` con Asterisk caído no necesita marcar
nada. Antes de reclamar nada resetea los `SENDING` que dejó un proceso muerto
(`ResetStaleWebhooks`). Como el claim es atómico, un flush y un `run` vivo pueden
convivir sin entregar dos veces el mismo job. Exige `--campaign` o
`--all-campaigns`.

### `webhooks purge`

```bash
goivr webhooks purge --state SENT --older-than 720h --dry-run
# dry run: 812 job(s) selected (SENT=812)
goivr webhooks purge --state SENT --older-than 720h
```

Borra `webhook_queue` ya resuelta (`SENT`, `DEAD`) más vieja que
`--older-than`. El umbral es obligatorio y `PENDING`/`SENDING` se rechazan: esos
jobs se los deben a un lead que pulsó 1. Sin `--state` el default es `SENT` +
`DEAD`.

---

## `db` — mantenimiento del fichero

```bash
goivr db status
# database:       ./goivr.db
# schema version: 7
# size:           112.0 KiB (28 pages x 4096 bytes)
# reclaimable:    0 B (0 free pages; `goivr db vacuum`)
# journal mode:   WAL
```

`db status` imprime tamaño, páginas libres, modo de journal, versión de esquema,
una fila por tabla y los contadores que exigen atención (webhooks encolados y
muertos, ejecuciones abiertas y huérfanas). Es solo lectura: se puede lanzar con
un `run` marcando.

| Subcomando | Qué hace |
| --- | --- |
| `db status` | Informe de tamaño, páginas libres, filas y avisos (incluye los índices que faltan) |
| `db check` | `PRAGMA quick_check` + coherencia de esquema + `foreign_key_check`; sale con error si algo falla |
| `db update` | Construye los índices del plan que falten: es el comando de actualización tras cambiar de versión |
| `db backup --out <ruta>` | `VACUUM INTO`: copia consistente en caliente; falla si el destino existe |
| `db prune` | Borra historia antigua con umbral explícito (`--calls-before`, `--webhooks-before`, `--runs-before`); primero cuenta, solo borra con `--yes` |
| `db vacuum` | `VACUUM`: devuelve las páginas libres e informa de cuánto recuperó |

```bash
goivr db prune --calls-before 720h
# prune would delete: call_logs=1200 webhooks=0 runs=0
# nothing written: pass --yes to delete these rows
goivr db prune --calls-before 720h --yes
goivr db vacuum
# size before: 112.0 KiB (48.0 KiB reclaimable)
# size after:  64.0 KiB (48.0 KiB reclaimed)
```

`db prune` sin ningún umbral devuelve error en vez de vaciar la historia. Nunca
toca leads, campañas ni listas; no purga `PENDING`/`SENDING` ni una ejecución
abierta, que es lo único que todavía puede cerrarse con su motivo real.

### `db update` — índices para bases grandes

Con cientos de miles de `call_logs`, los dashboards (`goivr tui`, `goivr status
--watch`, `goivr campaigns`) agregan esa tabla por resultado, por causa de colgado
y por lista dentro de una ventana temporal. Los índices cubrientes que convierten
esas agregaciones en *index-only scan* se construyen una sola vez:

```bash
goivr db backup --out antes-de-update.db   # un índice cubriente ocupa casi lo que call_logs
goivr stop --campaign promo                # CREATE INDEX toma el lock de escritura
goivr db update --dry-run                  # plan, filas y tamaño estimado por índice
goivr db update
# missing indexes: 2
#   idx_call_logs_campaign_window   CREATE INDEX IF NOT EXISTS ...
# size before: 812.0 MiB (+12.0 MiB WAL)
#   built idx_call_logs_campaign_window     4120ms
# built 2 index(es); size after: 1.4 GiB, delta 590.0 MiB
```

- **Cuándo hace falta.** Una base nueva o pequeña no lo necesita: el arranque
  construye solo los índices que faltan mientras la tabla quepa en unos pocos
  miles de filas (`autoIndexMaxRows`). Por encima, el arranque los salta y el
  comando explícito es el único camino, para no tomar el lock de escritura en
  cada inicio.
- **Qué se bloquea.** `db update` se niega a correr con un `goivr run` marcando
  (latido fresco en `run_state`), porque con `busy_timeout` a 5 s el dialer
  empezaría a fallar transiciones de lead. `--force` acepta esa ventana corta de
  bloqueo; detener la campaña con `goivr stop` es la otra opción.
- **Cómo saber que falta.** `goivr db status` imprime `indexes: N missing` con
  los nombres, y `goivr db check` los incluye como incoherencia de esquema. Un
  dashboard que tarda segundos después de actualizar el binario es casi siempre
  un `db update` pendiente.

---

## `tui` — interfaz interactiva

```bash
goivr tui                                  # contra ./goivr.db
goivr --db /srv/goivr/goivr.db tui        # contra otra base
goivr tui --debug                          # logs de cada comando a stderr
```

Abre una interfaz a pantalla completa que cubre **todos** los comandos y flags
de la CLI. No reimplementa lógica: los paneles leen el mismo SQLite que
`status` y cada acción ejecuta el comando real en proceso, así que las guardas
de la CLI siguen decidiendo (un `reset` se niega a tocar leads transitorios sin
`--force`, `lists delete` se niega con leads `INTERESTED_1`, `setup --dry-run` no
escribe, `run` se niega sin listas `ACTIVE`).

Los flags globales valen para toda la sesión: `--db` elige la base (se crea y
migra si no existe, igual que `init`), y `--debug`/`--log-level` fijan el logger
de cada comando que se lance desde los formularios.

Necesita un terminal interactivo: si la salida está redirigida o `TERM=dumb`,
falla y remite a los comandos normales, que no cambian para scripts, `systemd`
ni `cron`.

### Pantallas

| Pantalla | Qué muestra | Teclas |
| --- | --- | --- |
| Campañas (inicio) | Una fila por campaña con estado, contadores (`DIAL`/`RINGING`/`INCALL` = desglose de claims vivos, ver leyenda) y `RUN` = run vivo. Bajo la tabla, una línea indica las teclas de la campaña seleccionada (`N` renombrar, `C` clonar, `a`/`A` activar/archivar, `d` borrar) | `enter` detalle · `c` crear · `C` clonar · `N` renombrar · `a`/`A` activar/archivar · `d` borrar · `i` importar · `s` setup · `e` export · `R` run · `x` stop · `w` webhooks · `u` runs · `m` mantenimiento |
| Campaña · Overview | Dashboard en vivo: barra de progreso (finalizados / total, pendientes, ETA), barra de canales (`live`/`max-channels`, cola esperando semáforo), pipeline (`Dialing`/`Ringing`/`In call (IVR)`), outcomes con porcentajes (pressed 1, answered sin 1, no answer, busy, failed), salud (ASR, conversión, CPS observado frente al configurado, webhooks), ranking de causas, listas y avisos. Se refresca solo cada 2 s | `i` importar · `R` run · `x` stop · `↑/↓` línea · `pgup/pgdn` página · `g`/`G` inicio/fin |
| Campaña · Lists | Listas con estado, contadores (mismo desglose `DIAL`/`RINGING`/`INCALL` que la tabla de campañas) y origen | `p` pausar · `a` activar · `A` archivar · `d` borrar · `P` pausar todas menos la última · `i` importar · `n` crear |
| Campaña · Leads | Leads con filtros de estado, teléfono y lista | `f`/`F`/`L` filtros · `S` set-state · `X` reset · `enter` lookup |
| Campaña · Calls | `call_logs` con filtros de outcome, teléfono y fecha | `o`/`F`/`s` filtros · `enter` lookup |
| Campaña · Runs | Historial de ejecuciones de la campaña con estado derivado | `f` filtro de estado · `x` stop de la campaña · `enter` `runs show` |
| Campaña · Config | Campos guardados, ajuste por formulario dinámico | `s` o `enter` editar con `setup` |
| Webhooks | `webhook_queue` con intentos, próximo intento y último error | `R` retry (con confirmación) · `o` flush · `p` purge en dry-run · `f` filtro de estado · `enter` lookup |
| Runs | Todas las ejecuciones, la viva marcada | `f` filtro de estado · `x` stop de esa campaña · `enter` `runs show` |
| Mantenimiento | Tamaño, páginas libres, filas por tabla, muertos y huérfanos | `b` backup · `p` prune en dry-run · `enter` `db status` completo |
| Run | Salida del hijo `goivr run`, PID, tiempo, drenado | `enter` arrancar · `s` stop · `i` `--log-level info` · `d` `--debug` · `D` `--allow-duplicate-run` |
| Paleta (`:`) | Todos los comandos de la CLI, filtrados al escribir | `enter` abrir su formulario · `esc` cancelar |

Globales: `esc` o `q` atrás, `?` ayuda, `r` refrescar, `:` paleta, `ctrl+c`
salir.

Los contadores de las tablas de **Campañas** y de la pestaña **Lists** separan los
tres estados transitorios, que son adyacentes: `DIAL + RINGING + INCALL` es el
total de leads reclamados (lo que `goivr status` imprime como `IN_PROGRESS`).

| Columna | Contenido |
| --- | --- |
| `DIAL` | Leads `DIALING`: reclamados de SQLite esperando un canal libre del semáforo. Pueden superar `max-channels` sin que nada esté roto |
| `RINGING` | Llamadas sonando en Asterisk (evento AMI observado) |
| `INCALL` | Llamadas contestadas y en curso en el IVR. `RINGING + INCALL` son los canales realmente ocupados |
| `1` / `ANSWER` / `FAIL` | Pulsaron `1`, contestaron sin pulsar nada y fallo de originación |

`NA` (`NO_ANSWER`) y `BUSY` ya no tienen columna en esas tablas: son resultados
reintentables y se leen en el bloque `OUTCOMES` del Overview y en la salida de
`goivr status`. El detalle completo sigue disponible por lead en la pestaña
**Leads** y en `goivr campaigns`.

El Overview es el dashboard de la campaña: se refresca solo cada 2 s y el CPS
observado y el ETA salen del delta entre dos refrescos consecutivos (la primera
lectura muestra `measuring` y usa la ventana de `call_logs`, igual que `goivr
status` de un disparo). En un terminal de menos de ~32 filas el contenido no cabe
y se desplaza con las teclas de scroll, que nunca empujan la barra de estado
fuera de la pantalla.

`status --watch` **no** se ejecuta desde los formularios: dentro de Bubble Tea
sería un bucle infinito de redibujado con su propio manejador de `SIGINT`. El
formulario de `status` lo rechaza con un mensaje que remite al Overview o a
lanzarlo en un terminal aparte; `status` sin `--watch` sí funciona y muestra su
salida tal cual.

### Formularios derivados de los flags

Cada formulario se genera interrogando a `pflag`: la TUI pide los flags del
comando y elige widget por tipo (`bool` → interruptor, `string`/`int`/`duration`
→ campo de texto, `stringSlice`/`stringArray` → entrada repetible). Un flag
nuevo aparece solo, y el formulario muestra la línea `$ goivr <comando> …` que
va a ejecutar. Los campos vacíos no se envían, así el default de la CLI se
aplica como si se escribiera en la shell. `ctrl+o` abre el selector de ficheros
en `--file`/`--out`.

Al final de la lista de campos hay una fila `▶ run`, que es una parada más del
ciclo de foco: se llega con `tab`/`↓` hasta ella (o con `shift+tab`/`↑` desde el
primer campo, porque el foco envuelve) y se envía con `enter` o `space`. Un
comando sin flags (`init`, `campaigns`, `stop` sin `--campaign`) abre con esa
fila ya enfocada, así que basta `enter`. El selector de ficheros usa la misma
idea con una fila `▶ apply`: `tab` alterna entre la lista y esa fila, y `enter`
o `space` ahí aplican lo elegido.

`ctrl+s` sigue funcionando como atajo para enviar y para aplicar, pero **no es
la única vía**: en las terminales con control de flujo activado (`stty ixon`, el
default de casi todas) `ctrl+s` es XOFF y la tecla ni siquiera llega al
programa; tmux y screen también la capturan. Si prefieres el atajo, `stty -ixon`
en la sesión lo arregla; si no, la fila `▶ run` funciona siempre.

### `run` como proceso hijo

`run` bloquea su proceso y gestiona sus propias señales, así que la TUI lo
arranca como hijo supervisado (`goivr --db <path> run --campaign X --yes`) en
una **sesión nueva** (`Setsid`), con la salida a un fichero temporal que se
volca en el panel:

- `s` escribe la marca de parada con `stop`, igual que desde otra terminal.
- Cerrar la pantalla de run no detiene la campaña: la campaña sigue marcando.
- Si sales de la TUI con un hijo vivo, se pregunta: dejarlo marcando, pararlo
  (`stop` y esperar el drenado) o cancelar.
- Reabrir la pantalla de run de esa campaña en la misma sesión muestra el hijo
  vivo en vez de ofrecer otro arranque.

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
