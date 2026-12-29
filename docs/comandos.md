# Comandos de goIVR

Tabla de referencia rápida de todos los comandos. El detalle de cada flag está
en [uso.md](uso.md); aquí tienes qué hace cada uno y un ejemplo listo para
copiar.

```bash
goivr [--db ruta] <comando> [flags]
```

## Tabla maestra

| Comando | Qué hace | Ejemplo |
| --- | --- | --- |
| `init` | Crea el fichero SQLite y aplica el esquema (idempotente) | `goivr init` |
| `import` | Carga números desde uno o varios CSV en una **lista** de la campaña; avisa si ya están en otra lista `ACTIVE` | `goivr import --campaign promo --list 2026-06-01 --create-list --file leads.csv` |
| `setup` | Guarda **toda** la configuración de la campaña sin marcar; si hay un `run` vivo avisa de qué campos se aplican en caliente y cuáles exigen reiniciar. `--max-attempts` / `--retry-outcomes` definen la política de reintentos y `--auto-reset` / `--auto-reset-limit` el auto-reset de las listas `ACTIVE` al agotarse la cola | `goivr setup --campaign promo --trunk PJSIP/troncal_salida --cps 5` |
| `run` | Marca los leads `PENDING` de las listas `ACTIVE` con la configuración guardada y entrega los webhooks. Se niega si otro `run` está marcando esa campaña (`--allow-duplicate-run` lo fuerza) o si no hay ninguna lista `ACTIVE` | `goivr run --campaign promo --yes` |
| `stop` | Detiene desde fuera un `run` en marcha: escribe la marca de parada y espera el drenado | `goivr stop --campaign promo` |
| `status` | Progreso de **una** campaña (contadores por estado), canales vivos y desglose por lista; `--watch` lo refresca | `goivr status --campaign promo --watch` |
| `campaigns` | Todas las campañas con estado, contadores y última ejecución; subcomandos `create`, `delete`, `rename`, `clone`, `archive`, `activate` | `goivr campaigns` |
| `runs` | Historial de ejecuciones (`goivr run`), una fila por ejecución con estado derivado y contadores; `runs show --id` da el detalle | `goivr runs --campaign promo` |
| `webhooks` | Cola de webhooks con intentos y último error; subcomandos `retry`, `purge`, `flush` | `goivr webhooks --state DEAD` |
| `db` | Mantenimiento del fichero SQLite: `status`, `check`, `backup`, `prune`, `vacuum` | `goivr db backup --out copia.db` |
| `lists` | Listas de una campaña con estado, origen y contadores; subcomandos `create`, `pause`, `activate`, `archive`, `delete` | `goivr lists --campaign promo` |
| `leads` | Leads de una campaña, filtrables por lista, estado y teléfono | `goivr leads --campaign promo --list 2026-06-01 --state PENDING` |
| `calls` | Intentos de llamada (`call_logs`), el más reciente primero | `goivr calls --phone 600111222` |
| `lookup` | Ficha completa de un número: lead + llamadas + webhooks | `goivr lookup --phone 600111222` |
| `reset` | Devuelve los leads de una campaña (o de una lista) a `PENDING` para remarcar | `goivr reset --campaign promo --list 2026-06-01 --dry-run` |
| `set-state` | Fuerza el estado de **un** lead | `goivr set-state --campaign promo --phone 600111222 --state PENDING` |
| `export` | Vuelca los leads de una campaña o, con `--since`/`--until`, el histórico de `call_logs` por fecha (todas las campañas si no se pasa `--campaign`) | `goivr export --since $(date -d yesterday +%F) --until $(date -d yesterday +%F) --out ayer.csv` |
| `tui` | Interfaz a pantalla completa sobre **todos** los comandos y flags: fachada de los mismos comandos, no una segunda implementación | `goivr tui` |
| `version` | Imprime la versión del binario | `goivr version` |

## Flags globales

| Flag | Default | Descripción |
| --- | --- | --- |
| `--db` | `./goivr.db` | Ruta del fichero SQLite; todos los comandos abren la misma base |
| `--debug` | desactivado | Activa el detalle de depuración (movimientos AMI, correlación, cada webhook entregado). **Gana siempre sobre `--log-level`** |
| `--log-level` | `error` | `debug`, `info`, `warn` o `error`. Por defecto solo se imprimen fallos: un `run` normal es mudo mientras marca. `--log-level info` recupera la línea por transición de lead |
| `--log-format` | `text` | `text` o `json` |

Los logs van a **stderr** y los datos a **stdout**, así que
`goivr campaigns | awk '{print $2}'` funciona sin filtrar líneas de log.

## Lectura vs escritura

| Tipo | Comandos | Toca la base |
| --- | --- | --- |
| Lectura | `status`, `campaigns`, `lists`, `leads`, `calls`, `lookup`, `export`, `version` | No (solo `SELECT`; `export` escribe un CSV en disco) |
| Escritura | `init`, `import`, `setup`, `run`, `stop`, `reset`, `set-state`, `lists pause|activate|archive|delete|create`, `campaigns create|delete` | Sí |

Ninguno de los comandos de escritura **borra** filas: `call_logs` es la
auditoría append-only y `webhook_queue` el outbox durable. Un `reset` cambia
`leads.state` y `leads.updated_at` y deja ambas tablas intactas. Las dos
excepciones son `lists delete`, que borra la lista y sus leads, y `campaigns
delete`, que borra la campaña con sus listas y leads: en ambos casos se
conservan `call_logs` y `webhook_queue`, porque guardan teléfono, nombre, lista y
(el nombre de) la campaña dentro de la propia fila y no cuelgan de `leads` ni de
`campaigns` por clave ajena.

## Ciclo de vida de una lista

| Estado | Se marca | Cómo se llega | Cómo se sale |
| --- | --- | --- | --- |
| `ACTIVE` | sí | `import --create-list`, `lists create`, `lists activate` | `lists pause`, `lists archive`, `lists delete` |
| `PAUSED` | no | `lists pause` (reversible) | `lists activate` |
| `ARCHIVED` | no | `lists archive` (terminal) | `lists activate` o `lists delete` |
| `DELETING` | no | `lists delete`, en su propia sentencia **antes** del borrado | solo termina cuando el borrado acaba; si se interrumpe, repetir `lists delete` |

`DELETING` es la marca transitoria que `lists delete` escribe antes de lanzar el
cascade: es lo que la TUI, `goivr lists` y `goivr status` ven **mientras** se
borran los leads de una lista grande (minutos). No se puede poner ni quitar a
mano: `lists pause/activate/archive` la rechazan. Como el dialer solo reclama de
listas `ACTIVE`, una lista `DELETING` deja de marcarse de inmediato.

`lists pause --campaign promo --all-but-last` es el comando diario: deja
`ACTIVE` solo la última lista creada y pausa las anteriores. Pausar una lista
mientras un `run` está en marcha surte efecto en la siguiente reclamación de
lote; las llamadas ya descolgadas terminan con normalidad.

## Migración desde una base sin listas

Al abrir una base v4 con el binario nuevo, la migración crea una lista `ACTIVE`
por campaña con **el nombre de la campaña**, repunta todos sus leads a ella y
rellena el teléfono, el nombre y la lista de los `call_logs` existentes. Un
`goivr import --campaign promo --file leads.csv` sin `--list` sigue apuntando a
esa misma lista, así que los scripts actuales no cambian. Conviene hacer copia
antes: `sqlite3 goivr.db ".backup goivr-v4.db"`.

Todos los comandos de lectura son seguros mientras `run` está trabajando sobre la
misma base: SQLite se abre en WAL con `busy_timeout=5000`, así que lectores y
escritor conviven.

## Estados del lead

| Estado | Significado | ¿`reset` lo devuelve a `PENDING`? |
| --- | --- | --- |
| `PENDING` | Nunca marcado (o devuelto a la cola) | Ya está |
| `DIALING` | `Originate` enviado, resultado desconocido | Sí, con `--force` (guarda anti-doble-marcado) |
| `RINGING` | Sonando | Sí, con `--force` |
| `IN_CALL` | Contestada, en curso | Sí, con `--force` |
| `INTERESTED_1` | Pulsó `1` | **No** por defecto; sí con `--include-interested` |
| `ANSWERED_NO_DTMF` | Contestó y no pulsó nada | Sí |
| `NO_ANSWER` | No contestó | Sí |
| `BUSY` | Ocupado | Sí |
| `FAILED` | `Originate` rechazado o canal que no subió | Sí |

## `campaigns` — todas las campañas

```bash
goivr campaigns
# ID  NAME         CREATED              LEADS  PENDING  ...  INTERESTED  ...  CALLS  HOOKS
# 1   promo-enero  2026-01-15 09:00:00  1200   834      ...  41          ...  1200   0
# 2   promo-feb   2026-02-01 10:00:00  800    800      ...  0           ...  0      0
```

Sin flags. `HOOKS` es la suma de webhooks pendientes y muertos de la campaña
(`status` los cuenta sobre toda la tabla; `campaigns` los separa por campaña).

`IN_PROGRESS` es la suma de `DIALING + RINGING + IN_CALL`. Para el desglose y para
los canales realmente ocupados usa `status`: ver
[uso.md](uso.md#status--progreso-y-canales-vivos).

## `leads` — listado de leads

```bash
goivr leads --campaign promo-enero --state BUSY
goivr leads --campaign promo-enero --state PENDING,FAILED --limit 100
goivr leads --campaign promo-enero --phone 600111
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña (obligatorio) |
| `--state` | todos | Filtra por estado; repetible o separado por comas |
| `--phone` | vacío | Coincidencia **parcial** sobre el número normalizado |
| `--limit` | `50` | Número máximo de filas |

## `calls` — historial de intentos

```bash
goivr calls --phone 600111222            # un número
goivr calls --campaign promo-enero --outcome BUSY --limit 20
goivr calls --since 2026-01-20 --outcome ORIGINATE_REJECTED
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | todas | Limita a una campaña |
| `--phone` | vacío | Coincidencia parcial; repetible para auditar varios números |
| `--outcome` | vacío | Filtra por resultado (`BUSY`, `NO_ANSWER`, `INTERESTED_1`, `ORIGINATE_REJECTED`, …) |
| `--since` | vacío | Solo llamadas iniciadas en o después de `YYYY-MM-DD` o RFC3339 |
| `--limit` | `100` | Número máximo de filas |

## `lookup` — auditoría de un número

```bash
goivr lookup --phone 600111222
goivr lookup --phone 600111222 --phone 600333444 --campaign promo-enero
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--phone` | — | Número a auditar (obligatorio); repetible |
| `--campaign` | todas | Limita el informe a una campaña |
| `--limit` | `50` | Filas máximas por sección de llamadas y de webhooks |

Imprime tres secciones por número: la ficha del lead (por campaña), sus filas de
`call_logs` y sus filas de `webhook_queue`. Es la forma de responder "¿qué pasó
con este número?" sin abrir SQLite a mano.

## `reset` — volver a marcar desde cero

```bash
goivr reset --campaign promo-enero --dry-run     # 1. ver qué cambiaría
goivr reset --campaign promo-enero               # 2. aplicar
goivr reset --campaign promo-enero --state BUSY  # solo los ocupados
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | ID o nombre de campaña (obligatorio) |
| `--include-interested` | `false` | Reinicia también los `INTERESTED_1` |
| `--state` | todos menos `PENDING`/`INTERESTED_1` | Limita el reset a esos estados |
| `--force` | `false` | Continúa aunque haya leads `DIALING/RINGING/IN_CALL` |
| `--dry-run` | `false` | Imprime el desglose sin escribir nada |

Qué **no** cambia:

- `attempts`, `last_uniqueid` e `interested_at` se conservan; `attempts` seguirá
  creciendo entre reinicios, así que refleja el total acumulado.
- `call_logs` y `webhook_queue` no se tocan nunca. Un lead que vuelva a pulsar
  `1` después de un reset generará una fila **nueva** de webhook.

Guarda de consistencia: si la campaña tiene leads en `DIALING/RINGING/IN_CALL`,
un `goivr run` puede estar activo y sostenerlos en memoria; volverlos a `PENDING`
provocaría marcarlas (y enviar webhooks) dos veces. El comando se niega salvo
`--force`. No es una confirmación interactiva: el comando nunca pregunta.

## `set-state` — cambiar un lead concreto

```bash
goivr set-state --campaign promo-enero --phone 600111222 --state PENDING
goivr set-state --lead-id 42 --state NO_ANSWER --dry-run
```

| Flag | Default | Descripción |
| --- | --- | --- |
| `--campaign` | — | Obligatorio con `--phone` |
| `--phone` | vacío | Número **exacto** del lead (o `--lead-id`) |
| `--lead-id` | vacío | ID numérico del lead, inmune a ambigüedades |
| `--state` | — | Estado destino (obligatorio) |
| `--dry-run` | `false` | Imprime el cambio antes/después sin escribir |

`--phone` exige una única coincidencia: un match parcial sería una escritura
ambigua, así que usa `--lead-id` cuando el número aparezca repetido. Los estados
transitorios (`DIALING`, `RINGING`, `IN_CALL`) **no** se pueden asignar a mano:
los escribe solo el correlador AMI.

## `campaigns` — ciclo de vida

Una campaña existe en dos estados: `ACTIVE` (se puede marcar e importar) y
`ARCHIVED` (se conserva todo, pero `run` e `import` la rechazan). Archivar no
borra listas, leads, `call_logs` ni `webhook_queue`: solo la retira de servicio.

| Subcomando | Qué hace |
| --- | --- |
| `campaigns create --campaign <n>` | Crea la fila vacía; después hay que pasar por `setup` |
| `campaigns rename --campaign <n> --to <nuevo>` | Cambia solo el nombre; falla si el destino existe |
| `campaigns clone --campaign <n> --to <nuevo>` | Copia la configuración en una campaña nueva y **vacía** (ni listas ni leads) |
| `campaigns archive --campaign <n>` | Pasa a `ARCHIVED`; se niega si hay un `run` vivo |
| `campaigns activate --campaign <n>` | Vuelve a `ACTIVE` |
| `campaigns delete --campaign <n>` | Borra listas y leads; conserva `call_logs` y webhooks |

```bash
goivr campaigns archive --campaign promo-enero --dry-run
goivr campaigns archive --campaign promo-enero
goivr campaigns clone --campaign promo --to promo-verano
```

El listado añade las columnas `STATUS` y `LAST_RUN` (inicio de la última
ejecución y su estado).

## `runs` — historial de ejecuciones

Cada `goivr run` escribe una fila durable en `runs` con su inicio, su fin, los
contadores que publicó el dialer y cómo terminó. El estado de una fila que nunca
se cerró es **derivado**: si su latido tiene más de 15 s, el proceso murió y se
muestra `CRASHED`.

```bash
goivr runs                                  # todas, la más reciente primero
goivr runs --campaign promo --limit 20
goivr runs --status CRASHED
goivr runs show --id 12                     # detalle + ventana de call_logs
```

Estados: `RUNNING`, `COMPLETED`, `STOPPED`, `FAILED`, `CRASHED`. El motivo de
parada y quién la pidió (`--requested-by` de `goivr stop`) quedan guardados en
la fila, así que la historia no depende de `run_state`, que se borra al salir.

## `webhooks` — la cola de entrega

```bash
goivr webhooks --state DEAD          # por defecto: PENDING, SENDING y DEAD
goivr webhooks --campaign promo --limit 100
goivr webhooks retry --campaign promo --dry-run
goivr webhooks retry --id 42 --id 43
goivr webhooks flush --campaign promo --timeout 60s
goivr webhooks purge --state SENT --older-than 720h --dry-run
```

- `webhooks retry` devuelve los jobs `DEAD` a `PENDING` (intentos a 0,
  `next_attempt_at` = ahora). La selección es **siempre explícita**: `--campaign`
  o `--id`. `last_error` se conserva para que la tabla siga explicando el fallo.
- `webhooks flush` arranca el mismo dispatcher que usa `run` y entrega lo que
  esté due ahora mismo, sin Asterisk. Antes resetea los `SENDING` huérfanos.
- `webhooks purge` borra solo `SENT`/`DEAD` y exige `--older-than`. `PENDING` y
  `SENDING` se rechazan: esos jobs se los deben a un lead que pulsó 1.

## `db` — mantenimiento del fichero

```bash
goivr db status                      # tamaño, páginas libres, filas por tabla
goivr db check                       # quick_check + esquema + claves foráneas
goivr db update                      # construye los índices que falten (tras actualizar)
goivr db backup --out copia.db       # VACUUM INTO, nunca sobreescribe
goivr db prune --calls-before 720h --dry-run
goivr db prune --calls-before 720h --yes
goivr db vacuum                      # devuelve las páginas libres
```

`db update` es el comando de actualización: aplica el plan de índices del binario
a un fichero creado por una versión anterior. Una base nueva o pequeña no lo
necesita (el arranque construye solo lo que falta mientras la tabla quepa en unos
pocos miles de filas), pero una que ya tiene cientos de miles de `call_logs` sí:
los índices cubrientes que convierten las agregaciones del dashboard en
*index-only scan* solo los construye este comando. `db status` y `db check`
imprimen los índices que faltan, así que una actualización pendiente se ve en
lugar de parecer una máquina lenta.

`CREATE INDEX` toma el lock de escritura del fichero, así que `db update` se niega
a correr con un `goivr run` marcando (latido fresco en `run_state`) salvo
`--force`; con `--dry-run` imprime el plan y el espacio estimado sin construir
nada. Lanza antes `goivr db backup`: un índice cubriente sobre `call_logs`
duplica aproximadamente el espacio de esa tabla. El comando informa del tamaño del
fichero antes y después y de los milisegundos de cada índice.

`db prune` sin ningún umbral no hace nada: hay que nombrar `--calls-before`,
`--webhooks-before` o `--runs-before`. Primero imprime el recuento y solo borra
con `--yes`. Nunca toca leads, campañas ni listas.

## Recetas

Reiniciar una campaña sin perder los interesados:

```bash
goivr status --campaign promo-enero
goivr reset --campaign promo-enero --dry-run
goivr reset --campaign promo-enero
goivr export --campaign promo-enero --only-interested --out interesados-antiguos.csv
goivr run --campaign promo-enero --yes
```

Los `INTERESTED_1` siguen en su estado y el siguiente `run` no los vuelve a
marcar. Si quieres una campaña literalmente de cero, añade
`--include-interested` **después** de exportar la lista de interesados.

Devolver solo los `BUSY` a la cola:

```bash
goivr leads --campaign promo-enero --state BUSY
goivr reset --campaign promo-enero --state BUSY
goivr setup --campaign promo-enero --cps 2      # si quieres bajar el ritmo
goivr run --campaign promo-enero --yes
```

Segunda oportunidad para un número concreto:

```bash
goivr lookup --phone 600111222
goivr set-state --campaign promo-enero --phone 600111222 --state PENDING --dry-run
goivr set-state --campaign promo-enero --phone 600111222 --state PENDING
goivr run --campaign promo-enero --yes
```

Auditar un número que se queja de no haber sido llamado:

```bash
goivr lookup --phone 600111222          # ¿existe el lead? ¿qué intentos hay?
goivr calls --phone 600111222 --since 2026-01-01
```

Si `lookup` no devuelve lead, el número no está en ninguna campaña: revísalo con
`goivr leads --campaign <campaña> --phone 600111222`, que hace búsqueda parcial.
