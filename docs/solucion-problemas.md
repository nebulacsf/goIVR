# Solución de problemas

Guía de incidentes: qué está fallando, por qué y qué comando lo confirma. Para el
detalle de configuración, ver [configuracion.md](configuracion.md); para el diseño,
[arquitectura.md](arquitectura.md).

## Tabla rápida

| Síntoma | Causa probable | Acción |
| --- | --- | --- |
| `could not reach AMI at …` | manager deshabilitado, `bindaddr` incorrecto, firewall o credenciales | `asterisk -rx "manager show settings"`; comprobar `nc <host> 5038` |
| `ami: login rejected: Authentication failed` | `secret` o usuario inexistente en `manager.conf` | `asterisk -rx "manager show user goivr"`; revisar que Vicidial no regeneró el fichero |
| `ami: login rejected` con credenciales correctas | falta el permiso de lectura o el usuario está en otro `manager.conf` incluido | revisar los `#include` de `manager.conf`; `manager show user goivr` |
| Leads `FAILED` en bloque | trunk mal escrito (`PJSIP/…` vs `SIP/…`) o peer caído | `asterisk -rx "pjsip show endpoints"` / `sip show peers`; `core show channels` |
| `Originate` rechazado con `CHANUNAVAIL` | trunk sin registrar, o prefijo de ruta ausente | `sip show peer Concentratrunk3`; corregir con `setup --number-prefix`; comparar con `setup --dry-run` |
| `campaign "x" has no configuration yet` | la campaña se creó con `import --create` pero nunca se configuró | `goivr setup --campaign x --trunk ...` (ver `campaigns`, columna `CONFIGURED`) |
| `no AMI secret` al lanzar `run` | ni la fila de la campaña ni `$GOIVR_AMI_SECRET` tienen secreto | `goivr setup --campaign x --ami-secret '...'` |
| `no confirmation read from stdin` | `run` sin `--yes` en un `systemd`/`cron` sin terminal | añadir `--yes` a la unidad o al `cron` |
| `Failed to authenticate on INVITE` + `circuit-busy`, leads `FAILED` en bloque | el carrier desafía el INVITE: From anónimo (falta `--originator`) o IP de origen no autorizada / sin credenciales digest en el peer | `sip set debug peer XXX`: si el From sale `anonymous@anonymous.invalid`, pasar `--originator`; si el carrier responde `401`/`407` con el From correcto, arreglar IP o `secret` en el peer (ver [configuracion.md](configuracion.md#la-troncal-del-carrier-sipconf--pjsipconf--iaxconf)) |
| Todos los leads `FAILED` con causa `shutdown` | se cerró el proceso con canales vivos y venció `--drain-timeout` | subir `--drain-timeout` o `TimeoutStopSec` de systemd |
| `originated=1` y `in_flight=1` congelado, `pending` intacto | Asterisk rechazó el `Originate`: no hay canal ni eventos | ver [Originate rechazado](#originate-rechazado-sin-canal-ni-eventos) |
| `run` termina con `originate rejected by Asterisk` | trunk, contexto, extensión o peer mal configurados | el mensaje incluye el texto de Asterisk; probar con `channel originate` |
| `run` lanzado en segundo plano no termina y no se ve nada en pantalla | es lo esperado: con el nivel por defecto (`error`) un `run` en marcha es mudo | `goivr stop --campaign x` para detenerlo, y `goivr status --campaign x` para ver el avance; `--log-level info` para seguir cada transición de lead |
| `call expired without a final AMI event` (WARN) | Asterisk no entregó `Hangup`/`OriginateResponse` o falló la correlación | `--debug`; revisar `read`/`eventfilter` del usuario AMI |
| `Hangup for an unbound channel` (solo con `--debug`) | se perdió el `VarSet` de `LEAD_ID`, o el `Hangup` es de un canal que no es de goivr (normal en un Asterisk compartido) | si aparece junto a `call expired without a final AMI event`, revisar `eventfilter` y `core set verbose 3` |
| Nunca aparece `pressed 1` | audio con `Playback` en vez de `Background`, o falta `Set(MARCA_UNO=1)` | revisar `extensions.conf`; `--debug` muestra los `VarSet` |
| Se oye silencio al contestar | prompt en codec no soportado (`.gsm` sin `codec_gsm`, o `g729`) | usar `.ulaw`/`.alaw`/`.wav` 8 kHz; `core show channel <canal>` |
| Leads atascados en `DIALING`/`IN_CALL` con el proceso muerto | `kill -9` o caída de la máquina: no hubo cierre limpio | relanzar `run`: la reversión de transitorios los devuelve a `PENDING` |
| `in progress` mucho mayor que `--max-channels` | `DIALING` incluye el lote reclamado antes de tener canal, o hay dos `run` sobre la campaña | `goivr status --campaign x --watch`: ver [in progress vs max-channels](#in-progress-vs-max-channels) |
| `status` enseña un `run` con latido `STALE` | el proceso murió sin limpiar `run_state` | el siguiente `run` lo purga al arrancar; comprueba con `ps -p <pid>` |
| `campaign "x" does not exist` | falta `--create` en el primer import | `goivr import --campaign x --file leads.csv --create` |
| `campaign "x" has no ACTIVE list` al lanzar `run` | todas sus listas están `PAUSED`/`ARCHIVED`, o nunca se importó nada | `goivr lists --campaign x`; `lists activate --campaign x --list <nombre>` o `import --create-list` |
| `run` termina pero `status` sigue mostrando `PENDING > 0` | esos `PENDING` viven en listas `PAUSED`/`ARCHIVED`, que no se marcan | `goivr lists --campaign x` (columna `STATUS`); activar la lista o `reset` para otra pasada |
| `campaign has no list "y"` en `import` | la lista no existe y no se pasó `--create-list` (el default solo auto-crea la lista con el nombre de la campaña) | añadir `--create-list` o `goivr lists create --campaign x --list y` |
| `list "y" has N INTERESTED_1 lead(s)` en `lists delete` | borrar la lista eliminaría esas filas de `export --only-interested` | `goivr lists archive --campaign x --list y` o `--force` (los `call_logs` y los webhooks se conservan igualmente) |
| `phone X matches N leads in campaign Y` en `set-state` | con dedup por lista el mismo número puede estar en varias listas | añadir `--list <nombre>` o usar `--lead-id` |
| `no usable phone numbers found` | CSV con cabecera rara o números por debajo de `--min-digits` | `goivr import … --dry-run --min-digits 3` para ver qué se descarta |
| Prefijo con espacios en el canal | `--number-prefix ' 69 '` en versiones anteriores a `setup` | ya se normaliza; comprueba con `setup --dry-run` |
| Webhooks en `DEAD` | endpoint caído más de 5 intentos | `goivr webhooks --state DEAD` para ver `last_error`; `goivr webhooks retry --campaign x` y `goivr webhooks flush --campaign x` |
| `database is locked` | dos procesos escribiendo en la misma base sin WAL | asegurar `journal_mode=WAL`; un solo `run` por campaña |

## Diagnóstico en Asterisk

```bash
asterisk -rx "manager show settings"        # puerto y bindaddr efectivos
asterisk -rx "manager show user goivr"      # permisos read/write del usuario
asterisk -rx "core show channels count"     # cuántos canales hay vivos ahora
asterisk -rx "core show channels verbose"   # quién está en cada canal
asterisk -rx "sip show peers"               # troncales sip_up / sip_down
asterisk -rx "pjsip show endpoints"         # equivalentes PJSIP
asterisk -rx "sip show peer Concentratrunk3"  # estado y codecs de un peer concreto
asterisk -rx "dialplan show ivr-marca1"     # confirmar que el contexto existe
asterisk -rx "core show function CHANNEL"   # sanity de funciones del dialplan
```

Ver el flujo AMI en directo (equivalente a lo que ve goivr con `--debug`):

```bash
asterisk -rx "manager show connected"
asterisk -rx "core set verbose 3"
tail -f /var/log/asterisk/full | grep -Ei 'VarSet|DTMFEnd|Hangup|Originate'
```

Si `dialplan show ivr-marca1` dice que el contexto no existe, el `Originate` se
acepta y la llamada muere al contestar: el lead acabará en `FAILED` o `NO_ANSWER`
sin haber oído nada.

## Originate rechazado: sin canal ni eventos

El síntoma es inconfundible en el log de `run`:

```
level=INFO msg="dialer: progress" originated=1 in_flight=1 interested=0 completed=0
```

Esa línea se repite indefinidamente y `finished:` muestra `pending` con casi todos
los leads y un único `failed`. Significa que **Asterisk nunca creó el canal**: la
acción `Originate` se rechazó en la capa AMI, así que no hay `Newchannel`, ni
`Hangup`, ni `OriginateResponse` que cerrar. `in_flight` no baja porque una llamada
rechazada no produce ningún evento final.

Las versiones anteriores a este arreglo dejaban el slot del semáforo ocupado para
siempre: con `--max-channels 1` la campaña quedaba congelada tras la primera
llamada. Ahora el rechazo se detecta en la propia respuesta `Response: Error`, el
lead vuelve a `PENDING`, el slot se libera y el `run` aborta con código 1.

### Triage en Asterisk (30 segundos)

```bash
# 1. ¿qué dijo Asterisk del intento? es la prueba directa
grep -iE "concentratrunk|unable to create channel|originate" /var/log/asterisk/full | tail -50

# 2. ¿existe y está registrado el peer del trunk?
asterisk -rx "sip show peer Concentratrunk3"   # o: pjsip show endpoint <peer>

# 3. ¿existe el contexto y la extensión del dialplan?
asterisk -rx "dialplan show ivr-marca1"

# 4. ¿el usuario AMI tiene los permisos y eventos necesarios?
asterisk -rx "manager show user goivr"

# 5. aislar goivr por completo: si esto tampoco crea canal, el problema es del trunk
asterisk -rx "channel originate SIP/Concentratrunk3/695551234567 extension s@ivr-marca1"
```

Mensajes típicos en `Response: Error` y su causa:

| `Message` de Asterisk | Causa |
| --- | --- |
| `Unable to create channel of type 'SIP' (cause 20 - Subscriber absent)` | el peer no existe o no está registrado |
| `No such context/extension` | `ivr-marca1` no está cargado, o falta la extensión `s` |
| `Originate failed` | el dialplan se cargó pero la llamada murió antes de contestar |

En SQLite, cada rechazo queda auditado sin tocar el estado del lead:

```bash
sqlite3 goivr.db "SELECT phone, outcome, hangup_cause FROM call_logs
                  WHERE outcome='ORIGINATE_REJECTED' ORDER BY id DESC LIMIT 10;"
```

### Rechazo síncrono ≠ pérdida de eventos

Son dos fallos distintos que en el log se parecen, y el diagnóstico los separa:

| | Rechazo síncrono | Pérdida de eventos |
| --- | --- | --- |
| Qué pasó | Asterisk devolvió `Response: Error` al `Originate` | el canal existió pero su evento final no llegó |
| Canal en Asterisk | ninguno | sí (`core show channels`) |
| Log de goivr | `originate rejected by Asterisk` y salida 1 | `call expired without a final AMI event` (WARN) |
| Estado del lead | vuelve a `PENDING`, `attempts` no sube | `FAILED`, `attempts` sube |
| Qué arreglar | trunk, contexto, extensión o peer | `read`/`eventfilter` del usuario AMI |

Si aparece el `WARN` del watchdog pero el audio sí se reprodujo, el problema está
en la suscripción AMI, no en el dialplan. Compara con `--debug`, que
muestra cada `Newchannel`, `VarSet`, `DTMFEnd` y `Hangup` recibido.

## In progress vs max-channels

Síntoma: `goivr status` muestra `in progress` muy por encima de
`--max-channels` (260 con `--max-channels 100`) y parece que hay 260 llamadas.

No las hay. `in progress` suma tres estados que significan cosas distintas:

| Estado | Qué demuestra | ¿Canal vivo? |
| --- | --- | --- |
| `DIALING` | el lead se reclamó de SQLite en un lote | **No necesariamente** |
| `RINGING` | Asterisk creó el canal | Sí |
| `IN_CALL` | el destinatario contestó | Sí |

El dialer reclama `--batch-size` leads de golpe (200 por defecto, 2 ×
`--max-channels`) y los marca `DIALING` en una sola transacción **antes** de
pasarlos por el semáforo de canales. Un run sano con `--max-channels 100` se ve
como `RINGING+IN_CALL ≈ 100` y `DIALING ≈ 100`, es decir ~200 "in progress".

Causas por orden de probabilidad, y cómo confirmarlas:

1. **`--batch-size` mayor de lo esperado** (p. ej. 300): todo el lote aparece
   como `DIALING` de golpe. Confírmalo con `goivr setup --campaign X --dry-run`,
   que imprime `batch-size`, o en el bloque `configuration` de `status`.
2. **Dos `run` sobre la misma campaña**: el semáforo es por proceso, así que dos
   procesos permiten hasta el doble de canales reales y reclaman el doble de
   `DIALING`. `status` lista un `PID` por proceso y avisa en `warnings`. El
   arranque del segundo deja el `WARN` `another goivr run is already dialing this
   campaign`.
3. **AMI sin `read=all`**: si faltan eventos, los leads se quedan en `DIALING`
   teniendo canal, no se liberan slots hasta `--call-timeout`, así que la barra
   de `LIVE PIPELINE` (`Channels`) sigue pegada al máximo mientras
   `In IVR (Answered)` no sube. Busca `call expired without a final AMI event`
   en el log.
4. **Restos de un run matado**: `DIALING` huérfano que solo se limpia al arrancar
   el siguiente `run`; `status` lo delata con un latido `STALE`.

El comando que resuelve la duda en cualquier momento:

```bash
goivr status --campaign promo --watch          # refresco cada 5 s
goivr status --campaign promo --interval 2s    # más fino, más carga de lectura
```

Lee el panel así: si la barra de `LIVE PIPELINE` está al máximo
(`Channels: [████] 100/100`), `Queue waiting channel` es el resto reclamado y
`In IVR (Answered)` avanza, no hay nada roto. Y si `Top Causes` lo domina una
única causa, el problema es de troncal o de lista, no de concurrencia:

| `Top Causes` dominante | Lectura | Acción |
| --- | --- | --- |
| `Unallocated number`, `No route to destination` | lista sucia: números inexistentes o mal formados | limpiar el CSV; revisar `--number-prefix` |
| `Normal Congestion` | troncal saturada o carrier rechazando por capacidad | bajar `--cps` / `--max-channels` |
| `Call rejected` | bloqueo o política del carrier (From no autorizado) | revisar `--originator` y el acuerdo |
| `(none)` | cierres sin `Hangup`: `Originate` rechazado o watchdog | `--debug`; `read=all` |

Para ver los canales reales desde Asterisk, `asterisk -rx "core show channels count"`.

## Consultas SQLite de inspección

```bash
# reparto de estados de la campaña
sqlite3 goivr.db "SELECT state, COUNT(*) FROM leads GROUP BY state ORDER BY 2 DESC;"

# teléfonos y motivos de los fallos
sqlite3 goivr.db "SELECT phone, last_uniqueid FROM leads WHERE state='FAILED' LIMIT 20;"

# últimos intentos con causa de colgado
sqlite3 goivr.db "SELECT phone, outcome, hangup_cause, finished_at
                  FROM call_logs ORDER BY id DESC LIMIT 20;"

# webhooks muertos y su error  →  goivr webhooks --state DEAD --limit 20
sqlite3 goivr.db "SELECT id, phone, attempts, last_error FROM webhook_queue WHERE state='DEAD';"

# cola pendiente  →  goivr db status
sqlite3 goivr.db "SELECT state, COUNT(*) FROM webhook_queue GROUP BY state;"

# reencolar los muertos (tras arreglar el endpoint)
#   →  goivr webhooks retry --campaign <nombre>  &&  goivr webhooks flush --campaign <nombre>

# devolver a PENDING un lead concreto para volver a marcarlo  →  goivr set-state
sqlite3 goivr.db "UPDATE leads SET state='PENDING' WHERE phone='5551234567';"

# comprobar que el índice de claim se usa
sqlite3 goivr.db "EXPLAIN QUERY PLAN
                  SELECT id FROM leads WHERE campaign_id=1 AND state='PENDING' ORDER BY id LIMIT 20;"
```

Que la última salga `USING INDEX idx_leads_campaign_state` es lo esperado; si sale
un `SCAN`, el esquema no se aplicó (revisar `PRAGMA user_version`).

## Preguntas frecuentes

**¿Puedo lanzar dos `run` sobre la misma campaña?**
No. El claim `UPDATE … WHERE state='PENDING'` es atómico y evita el doble marcado
del mismo lead, pero dos procesos duplican la presión sobre el trunk sin ganar
velocidad. Ver [operacion.md](operacion.md#un-solo-run-por-campaña).

**Maté el proceso con `kill -9` y hay leads en `IN_CALL`. ¿Están perdidos?**
No. Al arrancar, `run` revierte `DIALING`/`RINGING`/`IN_CALL` a `PENDING`. Los
`call_logs` de esos intentos se quedan sin fila de cierre, que es lo esperado.

**¿Se puede reimportar el mismo CSV?**
Sí, y es inocuo: `UNIQUE(list_id, phone)` hace que todo salga como
*duplicates skipped* al reimportar en la misma lista. Para añadir números nuevos
basta con un CSV con solo los nuevos. Si lo que quieres es volver a llamar a los
mismos números de ayer, impórtalos en una lista nueva (`--list 2026-06-02
--create-list`): el dedup es por lista, no por campaña.

**¿Por qué el lead quedó `ANSWERED_NO_DTMF` si el cliente dice que pulsó 1?**
Dos causas típicas: el audio usaba `Playback` (bloquea el canal, el dígito no
llega a la extensión `1`), o `dtmfmode` no es `rfc2833` en el peer. En ambos casos
no hay ni `DTMFEnd` ni `VarSet`, así que goivr no puede saberlo.

**¿El webhook se envía en el momento o al colgar?**
En el momento: `markInterested` corre en cuanto llega el `DTMFEnd`/`VarSet`, antes
del `Hangup`. El estado final del lead se escribe al colgar.

**¿Qué pasa si no configuro `--webhook`?**
El lead se marca `INTERESTED_1` igualmente, pero no se encola ningún job: así la
cola no se llena de filas imposibles de entregar.

**¿El prefijo de número se guarda?**
No. `--number-prefix` es configuración de la ejecución y hay que pasarlo en cada
`run`. La base guarda siempre el número importado, que es lo que devuelve
`export`.

**¿Puedo usar `--trunk Local` para reutilizar mi dialplan de Vicidial?**
Hoy no de forma fiable: el correlacionador empareja por `Uniqueid` y la pata
interna del canal `Local` trae otro. Ver
[arquitectura.md](arquitectura.md#limitación-canales-local).
