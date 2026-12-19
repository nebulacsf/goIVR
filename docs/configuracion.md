# Configuración de Asterisk

Todo lo que hay que tener en el PBX para que `goivr` funcione. Los ficheros de
ejemplo listos para copiar están en [`asterisk/`](asterisk/).

## `manager.conf` — el usuario AMI

`goivr` entra por el **Asterisk Manager Interface** (TCP, puerto `5038` por
defecto) y necesita dos permisos:

| Permiso | Por qué |
| --- | --- |
| `write = originate` | Para enviar `Action: Originate` |
| `read = all` | Para recibir `VarSet`, `DTMFEnd`, `Hangup` and `OriginateResponse`. Sin lectura amplia no verás los eventos de los canales que originaste |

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

Fichero completo con notas de seguridad y una variante endurecida con
`eventfilter`: [`asterisk/manager.conf`](asterisk/manager.conf).

Aplicar y verificar:

```bash
asterisk -rx "manager reload"
asterisk -rx "manager show user goivr"      # debe listar write=originate y read=all
asterisk -rx "manager show settings"        # puerto y bindaddr efectivos
```

Prueba de conectividad sin goivr:

```bash
nc 127.0.0.1 5038
Action: Login
Username: goivr
Secret: cambia_este_secret
Events: on
# respuesta esperada: Response: Success / Message: Authentication accepted
```

> **El socket AMI va en texto plano.** El `Login` lleva el secreto sin cifrar.
> No lo expongas a Internet: usa `bindaddr = 127.0.0.1` o una red privada, y si
> `goivr` corre en otra máquina, un túnel (WireGuard, stunnel).

> **En Vicidial el `manager.conf` puede ser regenerado** por los scripts de la
> página *Admin → Servers*. Verifica con `manager show user goivr` después de
> cualquier cambio de administración, y haz `manager reload` fuera de horas punta:
> las sesiones AMI de `cron`/`sendcron` se renegocian.

## La troncal del carrier (`sip.conf` / `pjsip.conf` / `iax.conf`)

`goivr` **no escribe configuración de Asterisk**: asume que el peer de salida ya
existe y se limita a nombrarlo en `--trunk`. La plantilla lista para pegar, con
chan_sip, PJSIP e IAX2, está en [`asterisk/trunks.conf`](asterisk/trunks.conf).

Si vienes de Vicidial, su página *Admin → Carriers* escribe estos mismos ficheros
en el host. La equivalencia con los flags de `goivr` es directa:

| Campo de Vicidial | Dónde vive | Equivalente en `goivr` |
| --- | --- | --- |
| **Account Entry** (`[BAJOCOSTO]` con `host=`, `allow=`, …) | `sip.conf` del Asterisk | Ninguno: el peer se queda en Asterisk, `goivr` sólo lo nombra en `--trunk` |
| **Dialplan Entry** (`Dial(SIP/BAJOCOSTO/52${EXTEN:…})`) | `extensions.conf` | `--trunk SIP/BAJOCOSTO` + `--number-prefix 52` |
| **Caller ID** de la campaña / el que sella el AGI | canal Asterisk, antes del `Dial()` | `--originator` |

El dial string que se envía es `<trunk>/<number-prefix><teléfono>`, así que un
`Dial(SIP/BAJOCOSTO/52XXXXXXXXXX)` de Vicidial se replica con
`goivr setup --campaign promo --trunk SIP/BAJOCOSTO --number-prefix 52` y los
números guardados **sin** el prefijo. Verifica el armado con `setup --dry-run` o
en el resumen que `run` imprime antes de pedir confirmación.

### Autenticación: por IP o por credenciales

| Modalidad | Cómo se reconoce | Qué hay que configurar |
| --- | --- | --- |
| Por IP (habitual) | `sip show peer XXX` muestra `Secret: <Not set>` y `Status: OK` | Nada: el carrier autoriza la IP pública de este Asterisk |
| Por credenciales | El carrier responde `401 Unauthorized` / `407 Proxy Authentication Required` | `defaultuser=` + `secret=` (o `fromuser=`/`fromdomain=`) en el peer |

Un `401`/`407` en el INVITE significa que el problema está en **credenciales o en
la IP de origen autorizada**, nunca en el marcador: `goivr` ya construyó el mismo
dial string que usaría el dialplan a mano. Con auth por IP, la IP de la máquina
donde corre `goivr` debe ser la que el proveedor tiene habilitada.

> **En Vicidial estos ficheros se regeneran** desde la página de administración.
> El peer que ves en *Admin → Carriers* puede no coincidir con el cargado: la
> fuente de verdad es `asterisk -rx "sip show peer XXX"`. Compáralas cuando
> persigas una diferencia de comportamiento entre Vicidial y `goivr`.

Verificación de un peer concreto:

```bash
asterisk -rx "sip show peer SALIENTE"        # chan_sip: Status, Codecs, Secret, FromUser
asterisk -rx "pjsip show endpoint SALIENTE"  # PJSIP: endpoint, aor y auth
asterisk -rx "iax2 show peers"               # IAX2
```

## `extensions.conf` — el contrato del dialplan

`goivr` no ejecuta el dialplan: **origina el canal y lo entrega** a
`--context`/`--exten` (por defecto `ivr-marca1`/`s`). El dialplan debe:

1. contestar (`Answer()`),
2. reproducir el audio permitiendo DTMF (`Background`, no `Playback`),
3. esperar un dígito (`WaitExten`/`Read`),
4. si el dígito es `1`, ejecutar `Set(MARCA_UNO=1)`.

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

Fichero completo, con la variante basada en `Read()`:
[`asterisk/extensions.conf`](asterisk/extensions.conf).

Aplicar: `asterisk -rx "dialplan reload"`.

### `Background` vs `Playback`

`Playback()` bloquea el canal mientras suena el audio: un DTMF pulsado durante la
reproducción **no** llega a la extensión `1`. `Background()` reproduce sin
bloquear, y el dígito se procesa en cuanto se pulsa. Si usas `Playback`, el único
dígito que cuenta es el que se pulse durante el `WaitExten` posterior.

### Variables inyectadas

`goivr` envía `Variable: LEAD_ID=<id>`, `Variable: CAMPAIGN_ID=<id>` y
`Variable: LIST_ID=<id>` en el `Originate`. Están disponibles en el dialplan
como `${LEAD_ID}`, `${CAMPAIGN_ID}` y `${LIST_ID}`; no hay que declararlas. Se
fijan con un solo guion bajo, así que **no se heredan** a los canales hijos de
un `Dial()`.

Para leerlas en un log del dialplan:

```ini
 same => n,NoOp(lead=${LEAD_ID} campaign=${CAMPAIGN_ID} list=${LIST_ID})
```

### Detección del dígito `1`

`goivr` acepta dos vías, y usa la primera que llegue:

| Vía | Evento AMI | Requisito |
| --- | --- | --- |
| DTMF | `DTMFEnd` con `Digit: 1` | `dtmfmode=rfc2833` en el peer |
| Variable | `VarSet` con `MARCA_UNO=1` | `Set(MARCA_UNO=1)` en el dialplan |

La variable se considera "verdadera" con `1`, `true` o `yes`. Mantén el `Set()`
aunque uses DTMF: es la red de seguridad cuando Asterisk no emite `DTMFEnd` a los
oyentes AMI.

## Audio y códecs

El fallo más común en la primera prueba: **la llamada contesta y no se oye nada**.

- El nombre del `Background()`/`Playback()` es un *sound name* sin extensión;
  Asterisk busca en `/var/lib/asterisk/sounds/<idioma>/`.
- El fichero debe existir en un formato que el codec negociado soporte. Con
  `allow=ulaw`/`alaw`, sirve un `.ulaw`/`.alaw` o un `.wav` de 8 kHz. Un `.gsm`
  solo suena si `codec_gsm` está cargado.
- `g729` requiere el códec con licencia; no lo asumas disponible.
- Comprueba qué se negoció: `asterisk -rx "core show channel <canal>"` o
  `sip show peer <peer>`.

## Requisitos del peer/troncal

| Ajuste | Valor | Motivo |
| --- | --- | --- |
| `dtmfmode` | `rfc2833` | Es lo que produce `DTMFEnd` de forma fiable |
| `directmedia` / `canreinvite` | `no` | Asterisk debe quedar en el path de media para reproducir audio y ver el DTMF |
| `allow` | `ulaw`, `alaw` | Codecs con soporte de audio pregrabado |
| `insecure` | `port,invite` | Necesario con `type=peer` cuando el proveedor exige autenticación |
| `qualify` | `yes` | Detecta peers caídos antes de originar |

## Qué rechaza un `Originate` (y por qué aborta el `run`)

Una llamada puede morir en dos momentos muy distintos, y solo uno es un resultado
telefónico:

| Momento | Qué se ve en AMI | Qué hace goivr |
| --- | --- | --- |
| Asterisk rechaza la acción | la respuesta al `Originate` es `Response: Error`, sin eventos | revierte el lead a `PENDING`, libera el slot y **aborta el run** con código 1 |
| El canal existe y la llamada termina | `OriginateResponse` + `Newchannel`/`Hangup` | aplica el estado final normal (`BUSY`, `NO_ANSWER`, `ANSWERED_NO_DTMF`, `INTERESTED_1`) |

El primer caso es siempre un error de configuración, nunca del teléfono marcado:

- el peer del trunk no existe o no está registrado
  (`Unable to create channel of type 'SIP' (cause 20 - Subscriber absent)`);
- el contexto o la extensión no están cargados (`No such context/extension`);
- el dialplan existe pero la llamada muere antes de contestar (`Originate failed`).

Abortar en vez de continuar es deliberado: con el trunk roto, seguir marcando
quemaría la lista entera en segundos. El lead afectado y el resto del lote vuelven
a `PENDING`, y el error impreso incluye el texto literal de Asterisk.

Una llamada que sí creó canal pero nunca recibe evento final (pérdida de eventos o
correlación rota) la cierra el watchdog `--call-timeout` (por defecto `120s`),
marcándola `FAILED`: ver [uso.md](uso.md#comportamiento-durante-la-ejecución).

## Prefijo de ruta: troncales que lo exigen

Algunos switches no aceptan el número "tal cual" sino con un prefijo de ruta.
Vicidial lo hace con `Dial(SIP/Concentratrunk3/69${EXTEN:3})`: del `6525551234567`
quita 3 dígitos y antepone `69` → `695551234567`.

`goivr` **no** aplica transformaciones al importar. El número guardado es siempre
el del CSV; el prefijo se añade solo al construir el canal:

```bash
goivr setup --campaign promo --trunk SIP/Concentratrunk3 --number-prefix 69 \
  --cps 1 --max-channels 1
goivr run --campaign promo
# Channel: SIP/Concentratrunk3/695551234567   (lead 5551234567)
```

Verifícalo sin gastar llamadas:

```bash
goivr setup --campaign promo --trunk SIP/Concentratrunk3 --number-prefix 69 --dry-run
# channel sample: 5551234567 -> SIP/Concentratrunk3/695551234567   (lo imprime `run` antes de confirmar)
```

Qué implica el modo directo:

- Te saltas cualquier `AGI(agi://.../call_log)` del dialplan de Vicidial: esas
  llamadas **no** aparecen en `vicidial_log` ni en sus reportes; sí en el CDR de
  Asterisk.
- No se aplica ninguna otra transformación del dialplan (prefijos, strip de
  dígitos, selección de trunk). Todo eso hay que replicarlo con el CSV o con
  `--number-prefix`.
- Para reutilizar el patrón del dialplan haría falta `--trunk Local` más
  correlación por `Linkedid`, que esta versión no soporta. Ver
  [arquitectura.md](arquitectura.md#limitación-canales-local).

## Payload del webhook

Cuando un lead pulsa `1`, `goivr` encola un `POST` con `Content-Type:
application/json`:

```json
{
  "lead_id": 42,
  "campaign_id": 1,
  "list_id": 7,
  "list_name": "2026-06-01",
  "phone": "+34600111222",
  "state": "INTERESTED_1",
  "timestamp": "2026-01-15T09:30:12Z"
}
```

Notas de contrato:

- `timestamp` es RFC3339 en UTC.
- `phone` es el número de la base, sin prefijo de ruta.
- `list_id` y `list_name` son aditivos: identifican la carga diaria que produjo
  el lead. Un consumidor que solo lea `campaign_id`/`phone` sigue funcionando.
- Se considera entregado cualquier estado `2xx`; el resto cuenta como fallo.
- Si no se configuró `--webhook` ni `webhook_url` en la campaña, el lead **sí** se
  marca `INTERESTED_1` pero no se encola ningún job (así la cola no se llena de
  filas imposibles de entregar).
- Los reintentos usan backoff persistido; ver
  [operacion.md](operacion.md#webhooks).
