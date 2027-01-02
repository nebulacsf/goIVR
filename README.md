# goIVR — marcador automático IVR "Marca 1" para Asterisk

`goivr` es un binario único escrito en Go que orquesta campañas de llamadas
salientes a través de **AMI** (Asterisk Manager Interface) con control estricto
de CPS y de canales simultáneos, detecta si el destinatario pulsó `1` y dispara
un **webhook HTTP** por cada lead interesado.

- **Sin dependencias de runtime:** SQLite compilado dentro (driver
  `modernc.org/sqlite`, puro Go, sin CGo) y cliente AMI sobre TCP nativo. El único
  requisito en el host es conectividad con el puerto del manager de Asterisk.
- **Sin pérdida de progreso:** cada estado se persiste en SQLite; reiniciar el
  proceso no remarca leads terminados.
- **Sin pérdida de leads interesados:** el webhook se escribe en una cola durable
  (tabla `webhook_queue`) en la misma ruta de código que marca el lead
  `INTERESTED_1`, y se reintenta con backoff persistido.

```
CSV ──import──▶ SQLite(leads) ──run──▶ Dialer ──Originate(async)──▶ Asterisk
                                        │                             │
                                        │◀──── eventos AMI ───────────┘
                                        │   Newchannel/VarSet/Up/DTMFEnd/Hangup
                                        ▼
                              Correlator ──▶ leads(state) + call_logs
                                        └──▶ webhook_queue ──▶ POST JSON
```

## Campañas y listas

Igual que en Vicidial, hay dos niveles:

- **`campaign`** es la configuración permanente: troncal, CPS, canales, webhook,
  AMI. Se escribe con `setup` y no se cambia al subir leads.
- **`list`** es una carga de leads dentro de una campaña (un día, un lote, un
  proveedor). Su `status` decide si se marca: solo `ACTIVE` es elegible.

El día a día es «subir la lista de hoy y retirar las de ayer»:

```bash
goivr import --campaign promo --list 2026-06-01 --create-list --file leads.csv
goivr lists pause --campaign promo --all-but-last   # retira las anteriores
goivr run --campaign promo --yes                    # marca todas las ACTIVE
```

`lists pause/activate/archive` son un cambio de estado inmediato: no recalculan
los contadores de leads ni de llamadas, y escriben el lote entero en una sola
transacción (todo-o-nada).

Para **recargar** una lista que ya existe con el CSV corregido o del día, sin
borrarla ni cambiarle el nombre, `import --replace` la vacía antes de insertar:

```bash
goivr import --campaign promo --list 2026-06-01 --replace --file leads.csv
```

La fila de la lista sobrevive (mismo id, `status` y `source`), y con ella sus
leads `INTERESTED_1`: un número que vuelve a aparecer en el CSV nuevo se cuenta
como duplicado en vez de resucitar como `PENDING`, así que no se le llama ni se
le manda un segundo webhook. No hace falta `lists delete`. Si la lista tiene
llamadas en vuelo (`DIALING`/`RINGING`/`IN_CALL`) el vaciado se niega: para el
`run` con `goivr stop` o añade `--force`. `--dry-run` informa de cuántos leads
saldrían y cuántos `INTERESTED_1` se quedan, sin escribir nada. `call_logs` y
`webhook_queue` nunca se tocan.

Cada lista deduplica por `(list, phone)`, así que el mismo número puede volver a
marcarse en una lista posterior; el importador avisa si un número ya está en
otra lista `ACTIVE` de la campaña. Borrar una lista (`lists delete`) elimina sus
leads pero **no** su historial: `call_logs` y `webhook_queue` guardan teléfono,
nombre y lista dentro de la propia fila.

Las campañas se crean y se borran con `goivr campaigns create --campaign <name>`
(la fila vacía; `setup` la configura después) y `goivr campaigns delete
--campaign <name> [--dry-run] [--force]`, que se lleva sus listas y leads y
**conserva** `call_logs` y `webhook_queue` con el nombre de la campaña como
copia. El borrado se niega si hay un `run` vivo y, sin `--force`, si quedan
leads `INTERESTED_1`.

Administración del día a día:

```bash
goivr campaigns archive --campaign promo        # retirar de servicio sin borrar nada
goivr campaigns clone --campaign promo --to promo-2   # misma config, campaña vacía
goivr runs --campaign promo                     # historial de ejecuciones
goivr runs show --id 12                         # qué produjo esa ejecución
goivr webhooks --state DEAD                     # leads que pulsaron 1 y no se entregaron
goivr webhooks retry --campaign promo           # devolverlos a la cola
goivr webhooks flush --campaign promo           # entregarlos ahora, sin Asterisk
goivr db status                                 # tamaño, páginas libres, filas
goivr db update                                 # construye los índices que falten (tras actualizar)
goivr db backup --out copia.db                  # copia consistente (VACUUM INTO)
goivr db prune --calls-before 720h --dry-run    # retención con umbral explícito
```

Tras actualizar el binario sobre una base con cientos de miles de `call_logs`,
`goivr db update` construye una sola vez los índices cubrientes que hacen que las
agregaciones de `tui`/`status`/`campaigns` sean *index-only scan*; una base nueva
o pequeña no lo necesita (el arranque construye solo lo que falta) y `db status`
dice qué índices siguen pendientes. Detén el `run` antes (`goivr stop`) o acepta
la ventana de bloqueo con `--force`, y haz `db backup` primero.

Una campaña `ARCHIVED` conserva listas, leads e historial pero `run` e `import`
la rechazan hasta `campaigns activate`. Cada `goivr run` deja una fila durable en
`runs` (inicio, fin, contadores y motivo de parada), así que la historia no se
pierde al reiniciar. `setup --max-attempts N --retry-outcomes BUSY,NO_ANSWER`
activa la política de reintentos: cada arranque de `run` devuelve a `PENDING` los
leads en esos estados con intentos disponibles (`0`, el default, no reintenta).

`--auto-reset` (por defecto **on**) recicla las listas `ACTIVE` cuando el `run`
agota la cola: sin `PENDING` que reclamar y sin llamadas en vuelo, los leads
vuelven a `PENDING` y el mismo proceso sigue marcando. Nunca se reciclan
`INTERESTED_1` ni `ANSWERED_NO_DTMF`, ni los leads de listas `PAUSED`/`ARCHIVED`,
ni (con `--max-attempts N`) los que ya gastaron `attempts >= N`.
`--auto-reset-limit N` limita las pasadas **por ejecución**; `0` (el default) es
sin límite, así que un `run` así sólo termina con `goivr stop`, `SIGTERM` o un
error que aborte. `goivr runs show --id N` imprime las pasadas (`auto-resets`).

## Quickstart

```bash
go build -o goivr ./cmd/goivr                  # 0. Compilar (Go 1.22+)

goivr init                                     # 1. Crear la base de datos
goivr import --campaign promo --file leads.csv --create   # 2. Cargar el CSV
goivr setup --campaign promo \                 # 3. Configurar (no marca nada)
  --trunk PJSIP/troncal_salida --cps 5 --max-channels 20 \
  --webhook https://n8n.example.com/webhook/leads \
  --ami-secret '...'
goivr run --campaign promo                      # 4. Marcar (pide confirmación `y`)
goivr status --campaign promo                   # 5. Progreso
goivr stop --campaign promo                     # 5b. Parar desde otra terminal
goivr export --campaign promo --only-interested --out interesados.csv
                                               # 6. Leads que pulsaron 1
```

Configurar y ejecutar son dos fases distintas: `setup` escribe **toda** la
configuración en SQLite y no origina ninguna llamada, y `run` solo lee esa fila,
te enseña lo que va a hacer y arranca cuando escribes `y` (o directamente con
`--yes`, pensado para `systemd`/`cron`).

Inspección y reinicio de campañas:

```bash
goivr campaigns                                # todas las campañas y sus contadores
goivr leads --campaign promo --state BUSY      # filtrar leads por estado
goivr lookup --phone 600111222                 # ficha, llamadas y webhooks de un número
goivr reset --campaign promo --dry-run         # volver a PENDING; INTERESTED_1 se conserva
```

Antes de la primera llamada real, revisa lo que se guardaría sin gastar minutos:

```bash
goivr setup --campaign promo --trunk PJSIP/troncal_salida --dry-run
```

`run` sin `--yes` imprime la misma configuración, los contadores de la campaña y
el canal de ejemplo antes de pedir la confirmación. A partir de ahí, y sin
`--debug` ni `--log-level info`, el proceso **no imprime nada** mientras marca:
se puede lanzar con `screen` o `&` y consultar el progreso con `goivr status`.

Para detener una campaña en marcha desde otra terminal (o desde otro contenedor)
está `goivr stop`: escribe la marca de parada en SQLite y el `run` la obedece
igual que un `SIGTERM` (deja de originar, drena canales, vacía webhooks).

## Interfaz interactiva (`goivr tui`)

Con varias campañas, la CLI obliga a recordar flags y abrir terminales. `goivr
tui` abre una interfaz a pantalla completa sobre **todos** los comandos y flags:

```bash
goivr tui                       # contra ./goivr.db
goivr --db /ruta/goivr.db tui   # contra otra base
```

No reimplementa lógica: los paneles leen el mismo SQLite que `status` y cada
acción ejecuta el comando real en proceso, así que las guardas de la CLI siguen
decidiendo. Las pantallas son Campañas (inicio), Campaña (Overview · Lists ·
Leads · Calls · Config), Run y la paleta de comandos (`:`). Los formularios se
generan interrogando a `pflag`, de modo que un flag nuevo aparece solo; se
envían desde la fila `▶ run` al final con `tab` y `enter` (o `space`), sin
depender de `ctrl+s`, que muchas terminales interceptan como XOFF. En la
pantalla Campañas, `c` crea una campaña y `d` la borra (con confirmación que
dice qué se conserva).

La pestaña **Overview** es el dashboard en vivo: barra de progreso
(finalizados / total, pendientes, ETA), barra de canales (`live`/`max-channels` y
cola esperando semáforo), pipeline (`Dialing`/`Ringing`/`In call (IVR)`), los
outcomes con porcentajes (pressed 1, answered sin 1, no answer, busy, failed), el
bloque de salud (ASR, conversión, **CPS observado frente al configurado**,
webhooks) y los avisos que explican un número raro. Se refresca solo cada 2 s y
se desplaza con las teclas de scroll cuando el terminal es corto. `status
--watch` no se ejecuta dentro de la interfaz —sería un bucle infinito de
redibujado—: el formulario lo rechaza y remite al Overview o a un terminal
aparte.

`run` se lanza como hijo supervisado en una sesión nueva con su salida volcada en
el panel: `s` escribe la marca de `stop`, cerrar la pantalla no detiene la
campaña y salir de la TUI con un hijo vivo pregunta si dejarlo marcando o
pararlo.

Un comando que tarda —`lists delete` sobre 200k o 1M de leads, un `import`
grande, un `db backup`— se anuncia en dos tiempos: al pulsar la tecla aparece el
banner `running: goivr …` y la barra de estado muestra un spinner con el tiempo
transcurrido, y al terminar el banner dice cuánto tardó (`ok in 47s`). Mientras
corre un comando la TUI rechaza el siguiente con un aviso en vez de chocar
contra el lock de escritura, y `lists delete` marca la lista `DELETING` antes del
cascade, así que la fila lo dice mientras se borra. `r` recarga la pantalla
actual saltándose su caché; `ctrl+r` es el *hard refresh*: tira **todos** los
contadores cacheados de la pila y los vuelve a leer (útil si un borrado dejó una
tabla con números viejos).

La carga está partida en dos siempre que una pantalla mezcla identidad y
agregados, para que lo principal aparezca de inmediato:

- **Campañas**: los nombres, estados y el badge de run vivo salen de
  `CampaignShells` (una fila por campaña, sin agregar nada); los recuentos de
  leads, llamadas y webhooks llegan después desde `ListCampaignsWindow`.
- **Lists**: la identidad de cada lista (nombre, estado, creada, fuente) es un
  solo `ListHeaders`; `LEADS/PEND/DIAL/…` se piden aparte a `ListRowsWindow` y
  hasta que llegan se pinta `…`, nunca un `0` que nadie leyó.
- **Overview**: primero el campaign + heartbeats + watermark, luego el núcleo
  (cola viva, tasa, ventana, webhooks) y por último, en paralelo, el desglose
  por lista y el ranking de causas. Un ranking lento ya no frena la tasa ni el
  contador de cola, y lo ya pintado se conserva.

Los agregados se cachean por TTL y por `MAX(id)` de `call_logs` (el watermark):
si el log no creció, se reutiliza el número en vez de recalcularlo, y
`lists pause/activate/archive` es un simple cambio de estado que no recalcula
contadores.

La CLI de siempre no cambia: sigue siendo la que usan scripts, `systemd` y `cron`.
Teclas, pantallas y detalle de los formularios en
[docs/uso.md](docs/uso.md#tui--interfaz-interactiva).

## Requisitos

| Componente | Nota |
| --- | --- |
| Go 1.22+ | Solo para compilar; el binario es autocontenido |
| Asterisk con AMI | Puerto `5038` por defecto, usuario con `write=originate` y `read=all` |
| Dialplan | Contexto que reproduce el audio y hace `Set(MARCA_UNO=1)` al pulsar `1` |

## Documentación

| Documento | Contenido |
| --- | --- |
| [docs/instalacion.md](docs/instalacion.md) | Compilación, cross-compilación, `systemd`, permisos y ubicación de datos |
| [docs/comandos.md](docs/comandos.md) | Tabla maestra de todos los comandos, lectura vs escritura y recetas |
| [docs/uso.md](docs/uso.md) | Referencia completa de la CLI: flags, CSVs de entrada y salida |
| [docs/configuracion.md](docs/configuracion.md) | `manager.conf`, `extensions.conf`, códecs, prefijo de ruta, payload del webhook |
| [docs/arquitectura.md](docs/arquitectura.md) | Paquetes, correlador AMI, estados del lead, esquema SQLite |
| [docs/operacion.md](docs/operacion.md) | Dimensionado de CPS/canales, WAL, reintentos, Vicidial, límites conocidos |
| [docs/pruebas.md](docs/pruebas.md) | Tests unitarios, smoke sin Asterisk, end-to-end y resiliencia |
| [docs/solucion-problemas.md](docs/solucion-problemas.md) | Tabla síntoma/causa/acción, diagnóstico de Asterisk, consultas SQL, FAQ |
| [docs/](docs/README.md) | Índice de la carpeta y configuración de ejemplo |

Ficheros de configuración listos para copiar:
[`docs/asterisk/manager.conf`](docs/asterisk/manager.conf),
[`docs/asterisk/extensions.conf`](docs/asterisk/extensions.conf) y
[`docs/asterisk/trunks.conf`](docs/asterisk/trunks.conf).

## Licencia

Ver el repositorio.
