# Operación y escalado

Cómo dimensionar una campaña, qué pasa con la base de datos y los webhooks, y
cómo integrarse con un PBX ya en producción.

## Dimensionar CPS y canales

Los dos límites son independientes y responden a preguntas distintas:

| Flag | Limita | Qué protege |
| --- | --- | --- |
| `--max-channels` | Llamadas simultáneas en vuelo **por proceso** | La RAM del proceso, la CPU de Asterisk y la capacidad del trunk |
| `--cps` | Llamadas originadas por segundo | Al proveedor y al propio Asterisk (ráfagas de `Originate`) |

`--max-channels` no es un contador global: es el tamaño de un semáforo en memoria,
así que dos `run` sobre la misma campaña permiten el doble de canales reales
([Un solo `run` por campaña](#un-solo-run-por-campaña)). Tampoco es lo mismo que
los leads "en curso": el dialer reclama `--batch-size` leads de golpe y los marca
`DIALING` antes de que exista canal, así que `DIALING` puede superar
`--max-channels` sin ninguna llamada de más. Los canales vivos son
`RINGING + IN_CALL`, y eso es lo que muestra `goivr status --watch`
([uso.md](uso.md#status--progreso-y-canales-vivos)).

Regla práctica para no encolar canales en Asterisk ni saturar el trunk:

```
--cps ≈ --max-channels / duración_media_esperada_en_segundos
```

Ejemplos con una duración media de 20 s:

| `--max-channels` | `--cps` razonable | Efecto |
| --- | --- | --- |
| 5 | 0.25 | Una llamada cada 4 s; trunk pequeño o en pruebas |
| 20 | 1 | Régimen típico de campaña con un solo trunk |
| 100 | 5 | Requiere trunk con capacidad y Asterisk dimensionado |

El limitador es **estricto** (token bucket con ráfaga de 1): nunca sale un grupo de
llamadas de golpe al arrancar, ni siquiera al reanudar una campaña. `--cps 0`
desactiva el límite, útil en laboratorio y peligroso en producción.

Antes de escalar, comprueba la capacidad real del trunk:

```bash
asterisk -rx "core show channels count"
asterisk -rx "sip show peer Concentratrunk3"     # o: pjsip show endpoint <endpoint>
```

## Consumo de recursos

El proceso mantiene en memoria únicamente el estado de las llamadas en vuelo
(`map[ActionID]` y `map[Uniqueid]` en el correlacionador): unas decenas de bytes
por canal. Todo lo demás vive en SQLite. Con `--max-channels 100` el consumo es de
unos pocos MB más el runtime de Go; no crece con el tamaño de la campaña.

Las suscripciones AMI tienen cola con tamaño fijo (4096 eventos); un consumidor
lento **descarta** eventos en lugar de bloquear al lector del socket, y los
descartes se cuentan (`events_dropped` en el log final).

## Un solo `run` por campaña

El claim de leads es atómico (`UPDATE … WHERE state = 'PENDING'`), lo que evita
que dos procesos reclamen el mismo lead. Pero eso **no** convierte la ejecución en
segura: dos `run` sobre la misma campaña duplican la presión sobre el trunk, cada
uno con su propio limitador de CPS y su propio semáforo de `--max-channels`, y
ninguno de los dos ve los canales del otro. Configura `Restart=on-failure` y un
único servicio, no varios.

Por eso el segundo `run` **se niega a arrancar**: si `run_state` tiene un latido
fresco (< 15 s) de otro `PID`, el comando aborta con un mensaje que nombra el
proceso y remite a `goivr stop --campaign <campaña>`. `--allow-duplicate-run` es
la escapatoria explícita, bajo tu responsabilidad.

Aunque se use ese flag, los daños cruzados están acotados:

- `RevertTransientStates` solo devuelve a `PENDING` los leads cuyo `updated_at`
  es anterior a `ahora − 15 s`, así que las llamadas que el primer proceso tiene
  en vuelo no se reabren.
- `ResetStaleWebhooks` filtra por `campaign_id`: los jobs `SENDING` de otra
  campaña no se reenvían.
- El tope de canales sigue siendo **por proceso**: con dos `run` el techo real es
  la suma de ambos.

Ambos procesos se delatan a sí mismos: cada `run` publica su latido en
`run_state`. `goivr status --campaign X` lista un `PID` vivo por proceso y avisa
en `warnings` cuando hay más de uno.

Campañas **distintas** en paralelo sí son seguras: SQLite se abre en WAL con
`busy_timeout(5000)`, `synchronous(NORMAL)` y `_txlock=immediate`, así que hay un
escritor y lectores concurrentes; si dos escritores chocan, el segundo espera
hasta 5 s y, como peor caso, devuelve `SQLITE_BUSY` (error, nunca corrupción).

### Cambiar la configuración con la campaña en marcha

`goivr setup` sobre una campaña que está marcando **sí** llega al proceso vivo, en
el siguiente latido (≤ 5 s), para los campos recargables:

| Se aplica en caliente | Requiere reiniciar el `run` |
| --- | --- |
| `--trunk`, `--context`, `--exten`, `--number-prefix`, `--originator` | `--ami-host`, `--ami-port`, `--ami-user`, `--ami-secret` |
| `--cps`, `--max-channels`, `--batch-size` | `--webhook-workers` |
| `--call-timeout`, `--drain-timeout`, `--webhook` | |
| `--auto-reset`, `--auto-reset-limit` | |

Los de la derecha se deciden al construir el proceso (el cliente AMI y el pool de
webhooks), así que `setup` los guarda pero no los aplica: los lista por stderr
como "requiere un nuevo `goivr run`". El `setup` también avisa de que hay un
`run` vivo, para que no des por hecho que todo se aplicó.

Detalles que importan al operar:

- No hay columna de versión nueva: la recarga compara `configured_at`, que
  `setup` estampa en cada escritura. Dos `setup` dentro del mismo segundo son
  indistinguibles y el segundo cambio entra en el latido siguiente.
- Bajar `--max-channels` con llamadas vivas **no las corta**: conservan su slot y
  no se admite ninguna nueva hasta que la ocupación esté por debajo del nuevo
  tope. Subirlo despierta a los que esperan slot.
- Cambiar `--cps` reconstruye el ticker del limitador; los que ya esperaban turno
  esperan un tick del nuevo ritmo, así que subir el CPS no produce una ráfaga.
- El `--webhook` nuevo se estampa en los jobs que se encolen a partir de ese
  momento; los ya encolados conservan la URL con la que se escribieron.
- `status` avisa cuando el `max-channels` guardado no coincide con el que reporta
  el latido del proceso vivo.

Para escalar en volumen, la vía es una campaña por instancia (o varias bases y
trunks separados), no varios procesos sobre la misma campaña.

## La TUI en `screen`/`tmux`

`goivr tui` necesita un terminal interactivo (si la salida está redirigida o
`TERM=dumb` falla y remite a los comandos normales). En un servidor se lanza
dentro de `screen -S goivr` o `tmux new -s goivr` para poder reconectar:

```bash
screen -S goivr -dm goivr --db /var/lib/goivr/goivr.db tui
screen -r goivr
```

- **Lecturas**: la TUI mantiene un `*store.Store` de vida larga para los paneles
  y refresca cada 2 s; las escrituras abren handles cortos igual que la CLI. Es
  la misma convivencia WAL que `status --watch`, así que el `goivr.db-wal` de una
  campaña con mucha escritura crece como con cualquier otro lector.
- **`run` es un hijo**: se arranca con `goivr --db <path> run --campaign X --yes`
  en una **sesión nueva** (`Setsid`), con la salida a un fichero temporal. Cerrar
  la pantalla de run no para la campaña; salir de la TUI con un hijo vivo
  pregunta si dejarlo marcando o pararlo.
- **`stop` sigue siendo por SQLite**: `s` en el panel de run (o `x` en las tablas
  de campaña) ejecuta `goivr stop --campaign <x>`, el mismo que funciona desde
  otra terminal o contra un `run` lanzado por `systemd`.
- **Un solo `run` por campaña**: la guarda de `run_state` sigue aplicando; el
  interruptor `D` (`--allow-duplicate-run`) solo existe para el caso explícito y
  avisa de que duplica los canales reales.

## La base de datos

- **WAL y `busy_timeout`**: la base se abre con `journal_mode(WAL)`,
  `busy_timeout(5000)` y `synchronous(NORMAL)`. Los lectores (`status`, `export`)
  no bloquean al escritor (`run`), así que puedes consultar el progreso en vivo.
- **Ficheros**: junto a `goivr.db` aparecen `goivr.db-wal` y `goivr.db-shm`. Son
  normales; **no** los borres con el proceso activo.
- **Permisos**: `chmod 600 goivr.db` (contiene teléfonos y payloads).
- **Copia de seguridad**: con el proceso parado basta copiar `goivr.db`. En
  caliente, usa `goivr db backup --out copia.db`, que hace `VACUUM INTO` (la
  copia consistente que respeta WAL y un escritor vivo, sin necesitar `sqlite3`);
  nunca `cp` a pelo sobre una base en WAL. El comando falla si el destino ya
  existe: un backup que sobreescribe el de ayer no es un backup.
- **Crecimiento**: `call_logs` acumula una fila por intento y `webhook_queue` y
  `runs` crecen con cada campaña. En campañas grandes conviene purgar historia
  antigua con umbral explícito:

  ```bash
  goivr db status                                   # cuánto ocupa y qué hay
  goivr db prune --calls-before 720h --dry-run      # primero el recuento
  goivr db prune --calls-before 720h --yes
  goivr db prune --webhooks-before 2160h --runs-before 2160h --yes
  goivr db vacuum                                   # devuelve las páginas libres
  ```

  `db prune` nunca toca leads, campañas ni listas, no purga webhooks `PENDING`
  ni `SENDING` (se los debe a un lead que pulsó 1) y no purga una ejecución
  abierta, que es lo único que puede cerrarse todavía con su motivo real.

## Webhooks

Cada lead que pulsa `1` escribe un job en `webhook_queue` **antes** de intentar el
`POST`. Un `POST` se considera entregado con cualquier `2xx`; el resto es fallo y
programa un reintento con backoff persistido:

| Intento fallido | Espera antes del siguiente |
| --- | --- |
| 1.º | 1 minuto |
| 2.º | 5 minutos |
| 3.º | 30 minutos |
| 4.º | 30 minutos |
| 5.º | se marca `DEAD` |

Estados de un job: `PENDING` → `SENDING` → `SENT`, o `PENDING` → … → `DEAD`.

Al arrancar, los jobs que quedaron en `SENDING` (proceso muerto a mitad de envío)
vuelven a `PENDING`, y al apagar se drena la cola hasta 30 s.

Un endpoint caído deja jobs `DEAD` que ya no se reintentan solos: el backoff se
agotó. La recuperación es un comando, no SQL a mano:

```bash
goivr webhooks --state DEAD --campaign promo     # qué se perdió y por qué
goivr webhooks retry --campaign promo --dry-run  # cuántos volverían a la cola
goivr webhooks retry --campaign promo
goivr webhooks flush --campaign promo --timeout 60s
```

`webhooks retry` exige selección explícita (`--campaign` o `--id`), pone
`attempts = 0` y `next_attempt_at = now`, y conserva `last_error` para que la
tabla siga explicando el fallo original. `webhooks flush` corre el mismo
dispatcher que `run` sin necesidad de Asterisk, así que puedes recuperar la cola
con el troncal caído. El claim es atómico: un flush y un `run` vivo pueden
convivir sin entregar dos veces el mismo job.

Los jobs entregados o muertos se limpian con retención explícita:

```bash
goivr webhooks purge --state SENT --older-than 720h --dry-run
goivr webhooks purge --state SENT --older-than 720h
```

`PENDING` y `SENDING` no se purgan nunca: son leads que pulsaron 1 y todavía
esperan su `POST`.

Si no configuraste `--webhook` ni `webhook_url` en la campaña, el lead se marca
`INTERESTED_1` igualmente y **no** se encola nada: la cola no se llena de jobs
imposibles de entregar.

## Secretos

- El secreto AMI vive en la fila de la campaña (`goivr setup --ami-secret`). Escribe
  `--ami-secret` con el prompt del shell o con `read -s`, porque el flag queda en
  el historial y en `ps`/`/proc/<pid>/cmdline` mientras corre.
- La base guarda el secreto en texto plano: mantén `/var/lib/goivr/goivr.db` en
  `0600` y propietario `goivr`. El comando solo imprime `set`/`unset`, nunca el
  valor. `GOIVR_AMI_SECRET` sigue valiendo como respaldo cuando la columna está
  vacía (útil con `EnvironmentFile=/etc/goivr.env` y `chmod 600`).
- Rotación: cambia el `secret` en `manager.conf`, `manager reload` y
  `goivr setup --campaign <x> --ami-secret '<nuevo>'`; reinicia el servicio. El
  `run` reconecta y re-hace `Login` con el secreto nuevo; no hace falta reiniciar
  Asterisk.
- El socket AMI viaja en texto plano: si `goivr` no corre en el mismo host, usa un
  túnel. Ver [configuracion.md](configuracion.md#managerconf--el-usuario-ami).

## Integración con Vicidial

Hay dos formas de usar `goivr` sobre un Asterisk que ya opera Vicidial:

### Modo directo (soportado)

`goivr` origina contra el peer, igual que haría el dialplan, y entrega la llamada
contestada a su propio contexto de IVR:

```bash
goivr setup --campaign promo --trunk SIP/Concentratrunk3 --number-prefix 69 \
  --context ivr-marca1 --exten s --cps 1 --max-channels 5
goivr run --campaign promo --yes
```

Consecuencias que hay que tener presentes:

- El prefijo del dialplan hay que replicarlo con `--number-prefix` (o dejando el
  número ya formateado en el CSV). Ver
  [configuracion.md](configuracion.md#prefijo-de-ruta-troncales-que-lo-exigen).
- Te saltas el `AGI(agi://127.0.0.1:4577/call_log)`: esas llamadas no aparecen en
  los reportes de Vicidial. Sí aparecen en el CDR de Asterisk y en la base de
  `goivr`.
- No lances `goivr` sobre un trunk que el marcador predictivo de Vicidial esté
  saturando: cada uno tiene su propio control de ritmo y el trunk es compartido.
- El `manager.conf` de Vicidial puede regenerarse desde la interfaz web; verifica
  el usuario AMI después de cada cambio de administración.

### Modo a través del dialplan (no soportado en esta versión)

Reutilizar el patrón `_652.` con `Dial()` + AGI exigiría `--trunk Local` y
correlación por `Linkedid`, porque la pata interna del canal `Local` tiene otro
`Uniqueid`. Ver
[arquitectura.md](arquitectura.md#limitación-canales-local).

## Próximos pasos (fuera de la Fase 1)

- Panel web/API sobre la misma base de datos.
- Reintentos de leads `BUSY`/`NO_ANSWER` con límite configurable de intentos.
- Exportador Prometheus (`/metrics`): hoy el latido de `run_state` y
  `status --watch` cubren el CPS y los canales vivos sin dependencias externas.
- Firma HMAC de los webhooks.
- Correlación por `Linkedid` para soportar canales `Local` y dialplans con `Dial()`.
- `--channel-template` para trunks cuyo formato de canal no sea `<trunk>/<phone>`.
