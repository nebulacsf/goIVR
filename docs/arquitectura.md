# Arquitectura y diseño interno

Cómo está construido `goivr` por dentro: paquetes, flujo de datos, correlación de
eventos AMI y modelo de persistencia.

## Árbol del proyecto

```
goIVR/
├── cmd/goivr/main.go             # entry point: os.Exit(cli.Execute())
├── internal/
│   ├── cli/                      # comandos cobra
│   │   ├── root.go               # root, flags globales (--db, --log-*), logger, apertura del store
│   │   ├── init.go               # crea el fichero y aplica el esquema
│   │   ├── import.go             # importa CSV a una campaña
│   │   ├── leads.go              # parser CSV + normalización de teléfonos
│   │   ├── run.go                # orquesta store + AMI + dialer + webhooks + señales
│   │   ├── status.go             # resumen tabular de la campaña
│   │   ├── export.go             # exporta resultados a CSV
│   │   └── leads_test.go
│   ├── ami/                      # cliente AMI
│   │   ├── message.go            # tipo Message y parser de paquetes
│   │   ├── client.go             # dial, login, reconexión, dispatcher
│   │   ├── message_test.go       # parser (paquetes partidos, CRLF/LF, ruido)
│   │   └── client_test.go        # cliente contra un servidor AMI falso
│   ├── dialer/                   # motor de marcación
│   │   ├── dialer.go             # semáforo, Originate async, drenaje, shutdown
│   │   ├── ratelimit.go          # CPSLimiter (token bucket, burst = 1)
│   │   ├── correlator.go         # eventos AMI → estado del lead + outbox
│   │   ├── correlator_test.go
│   │   └── channel_test.go       # composición del channel string
│   ├── store/                    # persistencia SQLite
│   │   ├── schema.sql            # DDL embebido con //go:embed
│   │   ├── store.go              # migraciones + acceso a datos
│   │   ├── states.go             # estados del lead (única fuente de verdad)
│   │   └── store_test.go
│   └── webhook/
│       ├── dispatcher.go         # workers HTTP sobre la cola durable
│       └── dispatcher_test.go
├── docs/                         # esta documentación
└── go.mod / go.sum
```

## Flujo de datos

```
CSV ──import──▶ SQLite(leads) ──run──▶ Dialer ──Originate(async)──▶ Asterisk
                                        │                             │
                                        │◀──── eventos AMI ───────────┘
                                        │  Newchannel/VarSet/Up/DTMFEnd/Hangup
                                        ▼
                              Correlator ──▶ leads(state) + call_logs
                                        └──▶ webhook_queue ──▶ POST JSON
```

1. **`import`** normaliza y deduplica los teléfonos (`UNIQUE(list_id, phone)`)
   y los inserta como `PENDING` en la lista destino. Si el número ya está en otra
   lista `ACTIVE` de la campaña, avisa pero no bloquea.
2. **`setup`** escribe la configuración completa de la campaña en la fila de
   `campaigns` (incluido el secreto AMI) y no origina nada: la campaña queda
   preparada sin gastar una llamada.
3. **`run`** solo lee esa fila, imprime el resumen y espera confirmación (`--yes`
   la salta), revierte a `PENDING` lo que quedó en `DIALING`/`RINGING`/`IN_CALL`
   y va reclamando lotes.
3. Cada lead pasa por el **semáforo de canales** (`--max-channels`) y por el
   **limitador de CPS** antes de enviar el `Originate`.
4. El **correlacionador** liga `Uniqueid ↔ lead`, detecta el `1` y fija el
   estado final; escribe `call_logs` y libera el slot.
5. El **dispatcher** drena `webhook_queue` con N workers y backoff persistido.
6. En cada latido (5 s) el dialer re-lee la fila de la campaña y, si
   `configured_at` es más nuevo que la versión aplicada, publica un snapshot de
   configuración nuevo: es la recarga en caliente de `goivr setup`.

## Responsabilidad de cada paquete

| Paquete | Responsabilidad | No hace |
| --- | --- | --- |
| `internal/cli` | Parseo de flags, apertura del store, señales, cableado | No habla AMI ni decide estados |
| `internal/ami` | Transporte AMI: paquetes, login, reconexión, correlación `ActionID → respuesta` | No conoce leads ni campañas |
| `internal/dialer` | Ritmo (CPS), concurrencia (semáforo), `Originate`, correlación de eventos | No abre sockets ni escribe SQL |
| `internal/store` | Esquema, migraciones, claims atómicos, outbox | No conoce AMI |
| `internal/webhook` | Entrega HTTP y política de reintentos | No decide cuándo hay que avisar |

La regla de dependencias es unidireccional: `cli → {dialer, store, webhook}` y
`dialer → {ami, store}`. `ami` y `store` no dependen de nada del proyecto.

## Cliente AMI

### Parser de paquetes

AM I envía paquetes de cabeceras `Key: Value` terminados por una línea vacía
(`\r\n\r\n`). `ami.ReadMessage` lee desde un `*bufio.Reader` compartido y:

- acepta tanto `\r\n` como `\n` suelto (algunas compilaciones y fixtures);
- tolera líneas vacías entre paquetes y líneas que no son cabeceras;
- conserva cabeceras repetidas (`Variable:` aparece una vez por variable);
- devuelve el paquete parcial si el peer cierra el socket a mitad.

Un paquete TCP puede llegar partido en cualquier byte, incluso dentro del
terminador: por eso el `bufio.Reader` se reutiliza entre lecturas y
`ReadMessage` bloquea hasta ver la línea vacía.

### Ciclo de vida de la conexión

Una única goroutine (`Client.Run`) es dueña del socket:

```
dial ─▶ Login ─▶ [online] ─▶ readLoop ─▶ handle ─┬─▶ suscriptores (eventos)
   ▲                                             └─▶ mapa pending (respuestas)
   │                                                        ▲
   └──── backoff exponencial (1s → 30s, ±20% jitter) ────────┘
```

- **`Send(ctx, action)`** registra un canal en `pending[ActionID]` antes de
  escribir y espera la respuesta con timeout. Si no se proporciona `ActionID`,
  se genera uno único (`goivr-<hex>`).
- **`Subscribe(events...)`** entrega eventos por un canal con buffer; un
  consumidor lento pierde eventos (se cuentan en `Subscription.Dropped()`) en
  lugar de bloquear al lector.
- **`teardown()`** cierra todos los `pending` al caer la conexión, de modo que
  ningún `Send` espera una respuesta imposible.
- **Eventos sintéticos** `GoivrConnected`/`GoivrDisconnected` permiten al dialer
  pausar el origen de llamadas sin conocer el transporte.
- **`Ping`** periódico (`30s`) y `SetReadDeadline` detectan conexiones
  medio-abiertas (firewall silencioso, `kill -9` de Asterisk).

## Correlacionador de eventos

`dialer.Correlator` mantiene dos índices en memoria:

| Índice | Clave | Valor |
| --- | --- | --- |
| `byAction` | `ActionID` del `Originate` | estado de la llamada (lead, campaña, teléfono) |
| `byUnique` | `Uniqueid` del canal | el mismo estado |

El registro se hace **antes** de escribir el `Originate`, para que un evento que
llegue inmediatamente encuentre la llamada.

| Evento AMI | Efecto |
| --- | --- |
| `Newchannel` | Se ignora salvo para depuración: las variables no siempre vienen inline |
| `VarSet(LEAD_ID)` | Liga `Uniqueid` → lead: es el vínculo principal |
| `Newstate`/`Up` | Marca `answered` y persiste `IN_CALL` |
| `DTMFEnd Digit: 1` | Marca interés (vía primaria) |
| `VarSet(MARCA_UNO=1)` | Marca interés (vía de respaldo del dialplan) |
| `OriginateResponse` | Si `Response: Failure`, clasifica el rechazo (no habrá `Hangup`) |
| `Hangup` | Fija el estado final, escribe `call_logs` y libera el slot |

### Clasificación del estado final

```
interest  ─────────────────────────▶ INTERESTED_1
answered  ─────────────────────────▶ ANSWERED_NO_DTMF
reason/Cause = BUSY      (17) ─────▶ BUSY
reason/Cause = NO ANSWER (19) ─────▶ NO_ANSWER
rechazo / CHANUNAVAIL / CONGESTION ▶ FAILED
canal nunca contestado  ───────────▶ NO_ANSWER
```

`finish()` es idempotente (`callState.finished`): un `Hangup` duplicado y un
`OriginateResponse` tardío no vuelven a persistir ni liberan dos veces el
semáforo.

### Limitación: canales `Local`

El vínculo es por `Uniqueid`, y las variables se envían con un solo guion bajo
(`Variable: LEAD_ID=`), que **no se heredan** a los canales hijos. Con
`--trunk Local/...@contexto`, el `Dial()` interno crea una segunda pata con otro
`Uniqueid`: el `DTMFEnd`/`Hangup` pueden llegar con un `Uniqueid` no ligado y el
lead quedaría sin clasificar hasta el fin del drenaje.

Resolverlo requiere correlación por `Linkedid` (Asterisk 13+) y variables
heredables (`__LEAD_ID`). El modo directo (`SIP/peer/número`,
`PJSIP/endpoint/número`) no tiene este problema.

## Estados del lead

| Estado | Significado |
| --- | --- |
| `PENDING` | Sin marcar (o revertido tras un reinicio) |
| `DIALING` | `Originate` enviado, sin resultado aún |
| `RINGING` | Canal creado y ligado al lead |
| `IN_CALL` | Canal contestado (`Up`) |
| `INTERESTED_1` | El destinatario pulsó `1` → se encola webhook |
| `ANSWERED_NO_DTMF` | Contestó pero no pulsó nada |
| `NO_ANSWER` | No contestó (cause 19 / `NO ANSWER`) |
| `BUSY` | Ocupado (cause 17 / `BUSY`) |
| `FAILED` | Originate rechazado, `CHANUNAVAIL`, `CONGESTION`, shutdown… |

Los tres transitorios (`DIALING`, `RINGING`, `IN_CALL`) se revierten a `PENDING`
al arrancar `run`. Los terminales **nunca** se remarcan en una ejecución nueva:
es la garantía de que reiniciar no duplica llamadas.

## Esquema SQLite

```sql
campaigns(id, name UNIQUE, trunk, context, exten, webhook_url,
          cps, max_channels, number_prefix, originator, batch_size,
          drain_timeout_s, call_timeout_s, webhook_workers,
          ami_host, ami_port, ami_user, ami_secret,
          status, max_attempts, retry_outcomes, auto_reset, auto_reset_limit,
          configured_at, created_at)
lists(id, campaign_id → campaigns, name, status, source,
      created_at, updated_at, UNIQUE(campaign_id, name))
leads(id, campaign_id → campaigns, list_id → lists, phone, name, state, attempts,
      last_uniqueid, interested_at, updated_at, UNIQUE(list_id, phone))
call_logs(id, campaign_id, list_id, lead_id, phone, name, action_id, uniqueid,
          outcome, hangup_cause, started_at, finished_at, campaign_name)
webhook_queue(id, lead_id, campaign_id, list_id, list_name, campaign_name, phone,
              url, payload, attempts, state, next_attempt_at, sent_at,
              last_error, created_at)
run_state(campaign_id, pid, run_id, started_at, heartbeat_at, originated,
          interested, completed, in_flight, slots_used, max_channels,
          PRIMARY KEY (campaign_id, pid))
runs(id, campaign_id, campaign_name, pid, started_at, heartbeat_at, finished_at,
     status, stop_reason, stop_by, originated, interested, completed,
     auto_resets, cps, max_channels)

CREATE INDEX idx_leads_campaign_state      ON leads (campaign_id, state);
CREATE INDEX idx_leads_list_state          ON leads (list_id, state);
CREATE INDEX idx_lists_campaign_status     ON lists (campaign_id, status);
CREATE INDEX idx_call_logs_lead            ON call_logs (lead_id);
CREATE INDEX idx_call_logs_uniqueid        ON call_logs (uniqueid);
CREATE INDEX idx_call_logs_campaign_started ON call_logs (campaign_id, started_at);
CREATE INDEX idx_call_logs_campaign_phone  ON call_logs (campaign_id, phone);
CREATE INDEX idx_webhook_queue_due         ON webhook_queue (state, next_attempt_at);
CREATE INDEX idx_webhook_queue_lead        ON webhook_queue (lead_id);
CREATE INDEX idx_run_state_heartbeat       ON run_state (heartbeat_at);
CREATE INDEX idx_runs_campaign_started     ON runs (campaign_id, started_at DESC);
```

`campaigns` es configuración permanente y `lists` una carga de leads. Solo las
listas `ACTIVE` son marcables: el predicado vive en `ClaimPendingLeads`
(`JOIN lists li ON li.id = l.list_id WHERE li.status = 'ACTIVE'`), así que pausar
una lista a mitad de un `run` surte efecto en la siguiente reclamación de lote
sin tocar las llamadas en vuelo.

`call_logs` y `webhook_queue` son **autocontenidos**: guardan teléfono, nombre y
lista dentro de la propia fila y no tienen clave ajena a `leads`. Por eso
`lists delete` puede borrar la lista y sus leads (cascada desde `lists`) sin
perder el historial de llamadas ni los webhooks pendientes de sus interesados.
`lead_id` sobrevive como referencia informativa, sin FK.

`run_state` es el latido que cada proceso `run` reescribe cada 5 s y borra al
salir: es la única forma de que `status` vea el ocupado del semáforo y el CPS
real de un proceso del que no forma parte. Una fila por `(campaign_id, pid)`, así
que dos `run` sobre la misma campaña son dos filas y `status` puede avisar del
doble marcado.

`runs` es el gemelo **durable** de ese latido, añadido en el esquema v7: una fila
por ejecución, escrita en el mismo tick, que sobrevive al proceso. `run` la abre
en `cli/run.go` (que es quien conoce el motivo de parada y quién la pidió) antes
de marcar y la cierra al salir; `run_state.run_id` ata latido y ejecución, sin
cambiar el ciclo de vida de `run_state`. El estado de una fila abierta es
**derivado**: si su `heartbeat_at` supera el TTL de 15 s el proceso murió y se
lee como `CRASHED`; `BeginRun` cierra las huérfanas de su campaña al arrancar,
así que nunca hay dos caminos de escritura que puedan mentir.

`campaigns.status` (`ACTIVE`/`ARCHIVED`) y la política de reintentos
(`max_attempts`, `retry_outcomes`) también son columnas v7. Los reintentos no
viven en el bucle del dialer: cada arranque de `run` llama a `RevertRetryable`,
que devuelve a `PENDING` los leads en los estados configurados con
`attempts < max_attempts`, junto a `RevertTransientStates`. El backoff es
natural (una pasada por ejecución) y `attempts` sigue siendo la verdad.

Las columnas v8 son el **auto-reset**: `campaigns.auto_reset` (0/1, `DEFAULT 1`)
y `campaigns.auto_reset_limit` (`DEFAULT 0` = sin límite), más
`runs.auto_resets` con las pasadas que hizo una ejecución. A diferencia de los
reintentos, el auto-reset sí vive en el bucle del dialer: cuando
`ClaimPendingLeads` no devuelve nada y `correlator.InFlight()` es 0,
`originateLoop` llama a `Store.AutoResetCampaign` y sigue marcando en el mismo
proceso. Ese método devuelve a `PENDING` los leads de las listas `ACTIVE` que no
sean `PENDING`, `INTERESTED_1` ni `ANSWERED_NO_DTMF`, deja intactos los de
listas `PAUSED`/`ARCHIVED`, omite el reciclado entero si detecta algún estado
transitorio y, con `max_attempts > 0`, también excluye los leads con
`attempts >= max_attempts`. Sin `updated_at` de por medio: los leads que el run
acaba de marcar son justamente los que tiene que reciclar. Con
`auto_reset_limit` 0 (infinito) el bucle sólo sale por `goivr stop`, señal o
error abortable; con un tope, al agotarlo el run termina como `COMPLETED` con
`stop_reason = "auto-reset limit reached (N)"`. Ambos campos son recargables en
caliente (viajan en el snapshot del dialer y en `ApplyConfig`).

El DDL completo y comentado, fuente de verdad del esquema, es
[`../internal/store/schema.sql`](../internal/store/schema.sql). Se embebe en el
binario con `//go:embed` y se aplica en cada arranque (idempotente), con la
versión en `PRAGMA user_version`.

Qué índice sostiene qué consulta:

| Índice | Consulta que lo usa |
| --- | --- |
| `idx_leads_list_state` | `ClaimPendingLeads`: siguiente lote de `PENDING` de una lista `ACTIVE` |
| `idx_leads_campaign_state` | Contadores de campaña (`CampaignStats`, `ListCampaigns`) |
| `idx_lists_campaign_status` | Listas `ACTIVE` de una campaña |
| `idx_call_logs_lead` | Historial de intentos de un lead |
| `idx_call_logs_uniqueid` | Depurar una llamada concreta de Asterisk |
| `idx_call_logs_campaign_phone` | `lookup` y `calls --phone` sobre la columna `phone` del log |
| `idx_webhook_queue_due` | `ClaimDueWebhooks`: jobs vencidos |
| `idx_webhook_queue_lead` | Ver los webhooks de un lead |

### Claims atómicos

Tanto los leads como los webhooks se reclaman con `UPDATE` guardado por estado
dentro de una transacción (`_txlock=immediate`):

```sql
UPDATE leads SET state = 'DIALING' WHERE id IN (…) AND state = 'PENDING';
```

Solo el proceso que gana la carrera ve `RowsAffected > 0`, así que un lead nunca
se marca dos veces aunque haya dos `run` sobre la misma base.

## Cola durable de webhooks

Cuando un lead pulsa `1`, el correlador hace, en este orden:

1. `MarkLeadInterested` → el lead pasa a `INTERESTED_1` con `interested_at`;
2. `EnqueueWebhook` → fila en `webhook_queue` con el payload JSON ya serializado.

El orden importa: si el proceso muere entre los dos pasos, queda un lead
interesado sin job (recuperable consultando la base), no un job sin lead. Si no
hay URL configurada, el paso 2 se omite a propósito para no llenar la cola de
filas imposibles de entregar.

Ciclo de vida de una fila:

```
PENDING ──claim──▶ SENDING ──2xx──▶ SENT
   ▲                   │
   └──backoff◀──fallo──┘
                       └──5 intentos──▶ DEAD (visible en status y en SQL)
```

`SENDING` es transitorio: al arrancar, `ResetStaleWebhooks` devuelve a `PENDING`
lo que quedó colgado de un proceso anterior.

## TUI: identidad inmediata, estadísticas progresivas

El TUI (`internal/tui`) no bloquea la primera pintura de una pantalla en un
agregado. Cada lectura se parte en dos o más fases que viajan como `dataMsg`
independientes, cada una con su clave y su guarda de *single flight*:

| Pantalla | Fase inmediata (sin agregados) | Fases diferidas |
| --- | --- | --- |
| Campañas (raíz) | `CampaignShells` + `ListRunStates` + `CallLogWatermark` | `ListCampaignsWindow` (contadores) |
| Lista de una campaña | `ListHeaders` (nombre, estado, creada, fuente) | `ListRowsWindow` (recuentos y ventana) |
| Overview | `CampaignByName` + `ListRunStates` + watermark | `CampaignStats`, `CallRateSince`, `CallWindowStatsFor`, `WebhookQueueDepth`, y en paralelo el desglose por lista y el ranking de causas |

Reglas que sostienen el diseño:

- **Nunca un cero que nadie leyó**: mientras una fase no ha llegado, la columna o
  el bloque se pinta `…`; `0` se reserva para un dato realmente leído.
- **Fusión progresiva**: al llegar el núcleo del Overview se conservan los
  bloques de lista y causas ya pintados, y al llegar cada agregado solo se
  reemplaza su bloque, así que la pantalla no parpadea a ceros.
- **Caché por TTL + watermark**: los agregados pesados se cachean con
  `campaignsCacheTTL`, `listsCacheTTL` y `causesCacheTTL`, y su clave incluye el
  `MAX(id)` de `call_logs`; si el log no creció, el número se reutiliza y
  `r`/`ctrl+r` fuerzan la relectura.
- **El estado de la UI solo se toca en el bucle de eventos**: las claves de
  caché se consultan dentro de la lectura y se guardan al recibir el mensaje, de
  modo que ningún campo del panel lo leen dos goroutines a la vez.

El dialer y el esquema no participan de esto: es composición de lecturas, y las
consultas de identidad (`CampaignShells`, `ListHeaders`) se apoyan en los
índices de `internal/store/indexes.go`.
