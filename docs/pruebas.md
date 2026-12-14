# Pruebas

Qué se puede validar y con qué comando. Las tres primeras secciones **no**
necesitan Asterisk, que es lo que las hace útiles en CI y en cada cambio.

## Pruebas unitarias

```bash
go test ./...                 # suite completa
go test ./... -race           # con detector de carreras (recomendado antes de publicar)
go test ./... -count=1        # sin caché
go test ./internal/dialer/ -run TestCorrelator -v
```

Qué cubre cada fichero:

| Fichero | Qué valida |
| --- | --- |
| `internal/ami/message_test.go` | Parser de paquetes: CRLF canónico, `\n` suelto, paquetes partidos en cualquier byte del stream, ruido entre paquetes, cabeceras repetidas (`Variable:`) y `Encode()` |
| `internal/ami/client_test.go` | Cliente contra un servidor AMI falso: `Login`, correlación por `ActionID`, eventos a suscriptores, desconexión y reconexión |
| `internal/dialer/correlator_test.go` | `DTMFEnd` con `Digit: 1`, `VarSet(MARCA_UNO=1)`, rechazo de `Originate` (busy/no answer/congestion), `ANSWERED_NO_DTMF`, `Hangup` duplicado, `OriginateResponse` tardío y el limitador CPS |
| `internal/dialer/channel_test.go` | Construcción del canal: sin prefijo, con `--number-prefix`, prefijo con espacios y trunk `PJSIP/...` |
| `internal/store/store_test.go` | Esquema, importación con deduplicación, claims atómicos, reversión de transitorios, stats y cola de webhooks |
| `internal/webhook/dispatcher_test.go` | Entrega contra `httptest`: éxito, `5xx` con reintento, agotamiento del presupuesto → `DEAD` y payload correcto |
| `internal/cli/leads_test.go` | Parser CSV: cabecera autodetectada, normalización de teléfonos, filas cortas e inválidas |

Ninguno de estos tests abre un socket real ni necesita configuración externa.

## Smoke de la CLI (sin Asterisk)

Ejercita la base de datos, el parseo y la composición del canal con el binario real:

```bash
go build -o goivr ./cmd/goivr

printf 'phone,name\n+34 600 111 222,Ana\n600111333,Bob\nbad,Dave\n' > leads.csv

./goivr --db /tmp/t.db init
./goivr --db /tmp/t.db import --campaign promo --file leads.csv --create
./goivr --db /tmp/t.db import --campaign promo --file leads.csv     # 0 insertados (dedupe)
./goivr --db /tmp/t.db status --campaign promo
./goivr --db /tmp/t.db export --campaign promo --out /tmp/all.csv
./goivr --db /tmp/t.db setup --campaign promo --trunk SIP/Concentratrunk3 --number-prefix 69
./goivr --db /tmp/t.db campaigns                        # CONFIGURED=yes
```

`setup --dry-run` imprime la configuración que se guardaría, y `run` (sin `--yes`)
imprime el canal que se enviaría para el primer lead justo antes de pedir
confirmación:

```
channel sample: +34600111222 -> SIP/Concentratrunk3/69+34600111222
start dialing? [y/N]:
```

Y `export` debe devolver el número **sin** el prefijo, confirmando que el prefijo
no contamina la base.

## Prueba end-to-end con Asterisk

### 1. Preparar el PBX

Copia los ejemplos (o fusiónalos con tu configuración):

```bash
sudo cp docs/asterisk/manager.conf    /etc/asterisk/manager.d/goivr.conf
sudo cp docs/asterisk/extensions.conf /etc/asterisk/extensions.d/goivr.conf
# audio de prueba → /var/lib/asterisk/sounds/es/mensaje_marca1.{ulaw,wav}
sudo asterisk -rx "manager reload"
sudo asterisk -rx "dialplan reload"
sudo asterisk -rx "manager show user goivr"
```

### 2. Listener del webhook

```bash
python3 - <<'PY'
from http.server import BaseHTTPRequestHandler, HTTPServer
class H(BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get("Content-Length", 0))
        print("WEBHOOK:", self.rfile.read(n).decode(), flush=True)
        self.send_response(200); self.end_headers()
HTTPServer(("127.0.0.1", 8080), H).serve_forever()
PY
```

### 3. Campaña de una llamada

```bash
printf 'phone,name\n+34600111222,Yo\n' > yo.csv
export GOIVR_AMI_SECRET='...'
./goivr --db ./goivr.db init
./goivr --db ./goivr.db import --campaign prueba --file yo.csv --create
./goivr --db ./goivr.db setup --campaign prueba \
  --trunk PJSIP/troncal_salida --context ivr-marca1 --exten s \
  --cps 1 --max-channels 1 \
  --webhook http://127.0.0.1:8080/leads
./goivr --db ./goivr.db --debug run --campaign prueba
```

### 4. Qué debe verse

Por defecto `run` imprime **solo el resumen** y la confirmación: una vez arranca,
la consola queda muda mientras marca. Para seguir las transiciones de cada lead
hay que pasar `--log-level info`:

```
level=INFO msg="dialer: lead state" lead_id=1 phone=+34600111222 state=DIALING channel=PJSIP/trunk/+34600111222 action_id=goivr-...
level=INFO msg="dialer: lead state" lead_id=1 phone=+34600111222 state=RINGING uniqueid=...
level=INFO msg="dialer: lead state" lead_id=1 phone=+34600111222 state=IN_CALL uniqueid=...
level=INFO msg="dialer: lead pressed 1" lead_id=1 phone=+34600111222 source=dtmf
level=INFO msg="dialer: lead state" lead_id=1 phone=+34600111222 state=INTERESTED_1 uniqueid=... hangup_cause="Normal Clearing"
```

`dialer: progress` aparece cada 15 s mientras haya llamadas en vuelo. Con
`--debug` se añade el rastro AMI (`ami: logged in`, `Newchannel`, `VarSet`,
`MARCA_UNO`, `originate accepted`, `webhook: delivered`) y la correlación.

En el listener:

```json
{"campaign_id":1,"lead_id":1,"phone":"+34600111222","state":"INTERESTED_1","timestamp":"2026-01-15T09:30:12Z"}
```

Y al terminar:

```bash
./goivr --db ./goivr.db status --campaign prueba
./goivr --db ./goivr.db export --campaign prueba --only-interested --out interesados.csv
```

### 5. Probar sin gastar minutos

Si no quieres llamar a un móvil real, apunta el trunk a una extensión de
autoprueba del propio Asterisk que fije `MARCA_UNO=1` sola:

```ini
[ivr-selftest]
exten => s,1,Answer()
 same => n,Wait(1)
 same => n,Set(MARCA_UNO=1)     ; simula que el destinatario pulsó 1
 same => n,Hangup()
```

```bash
printf 'phone\n100\n101\n102\n' > lab.csv
./goivr --db /tmp/lab.db import --campaign lab --file lab.csv --create --min-digits 3
./goivr --db /tmp/lab.db setup --campaign lab --trunk Local \
  --context ivr-selftest --exten s --cps 2 --max-channels 2 \
  --webhook http://127.0.0.1:8080/leads
./goivr --db /tmp/lab.db --debug run --campaign lab --yes
```

Los tres leads deben acabar en `INTERESTED_1` y generar tres POST.

> Ojo: con `--trunk Local`, el `Set(MARCA_UNO=1)` se fija en la **misma** pata que
> ejecuta el dialplan de autoprueba, que es la que goivr originó, así que la
> correlación funciona. Lo que no funciona con `Local` es detectar DTMF/`Hangup`
> de una pata **hija** creada con `Dial()`; ver
> [arquitectura.md](arquitectura.md#limitación-canales-local).

## Pruebas de resiliencia

### Reinicio a mitad de campaña

```bash
./goivr --db ./goivr.db run --campaign prueba --cps 1 --max-channels 2 &
sleep 5
kill -TERM %1 ; wait
./goivr --db ./goivr.db run --campaign prueba --cps 1 --max-channels 2
```

Esperado: el primer `run` cierra limpio; el segundo loguea
`leads left mid-call by a previous run were reverted to PENDING` y retoma esos
leads.

### Caída de Asterisk

Con `run` activo:

```bash
sudo systemctl restart asterisk
```

Esperado: `ami: disconnected, retrying ... retry_in=...` si se lanzó con
`--log-level warn` o inferior (con el nivel por defecto, `error`, no se imprime),
el dialer **deja de reclamar** leads y, al volver, la campaña sigue. Los leads no
se pierden. (`ami: logged in` y las líneas `dialer: lead state` solo se ven con
`--debug` / `--log-level info`.)

### Parar desde otra terminal (`goivr stop`)

```bash
./goivr --db ./goivr.db run --campaign prueba --yes &
sleep 10
./goivr --db ./goivr.db stop --campaign prueba
```

Esperado: `stop requested for campaign prueba (id 1): pid <pid>`, después
`campaign prueba (id 1): pid <pid> stopped`; el `run` deja de originar, drena
los canales vivos hasta `--drain-timeout`, entrega los webhooks pendientes y sale
con código 0. La fila de `stop_request` queda consumida, así que un `run`
posterior no arranca parado. `--dry-run` enseña los PIDs objetivo sin escribir
nada, y sin `--campaign` se señaliza toda campaña con `run` vivo.

### Webhook muerto

```bash
./goivr --db ./goivr.db setup --campaign prueba --webhook http://127.0.0.1:9/nadie
./goivr --db ./goivr.db run --campaign prueba --yes
sqlite3 ./goivr.db "SELECT state, attempts, last_error FROM webhook_queue;"
```

Esperado: `PENDING` con `attempts` creciente y `next_attempt_at` en el futuro
(1m, 5m, 30m); tras 5 intentos, `DEAD`. Para volver a probar, reencola con el
`UPDATE` de [operacion.md](operacion.md#webhooks).

### Credenciales malas

```bash
./goivr --db ./goivr.db setup --campaign prueba --ami-secret incorrecto
./goivr --db ./goivr.db run --campaign prueba --yes
```

Esperado: fallo rápido y explícito (`ami: login rejected: ...` o
`could not reach AMI`), sin tocar la base. Ver
[solucion-problemas.md](solucion-problemas.md).
