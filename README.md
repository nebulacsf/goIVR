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

## Quickstart

```bash
go build -o goivr ./cmd/goivr                  # 0. Compilar (Go 1.22+)

goivr init                                     # 1. Crear la base de datos
goivr import --campaign promo --file leads.csv --create   # 2. Cargar el CSV
goivr run --campaign promo --trunk PJSIP/troncal_salida \
  --cps 5 --max-channels 20 --webhook https://n8n.example.com/webhook/leads
                                               # 3. Marcar (Ctrl-C para parar)
goivr status --campaign promo                  # 4. Progreso
goivr export --campaign promo --only-interested --out interesados.csv
                                               # 5. Leads que pulsaron 1
```

Inspección y reinicio de campañas:

```bash
goivr campaigns                                # todas las campañas y sus contadores
goivr leads --campaign promo --state BUSY      # filtrar leads por estado
goivr lookup --phone 600111222                 # ficha, llamadas y webhooks de un número
goivr reset --campaign promo --dry-run         # volver a PENDING; INTERESTED_1 se conserva
```

Antes de la primera llamada real, valida la configuración sin gastar minutos:

```bash
export GOIVR_AMI_SECRET='...'
goivr run --campaign promo --trunk PJSIP/troncal_salida --dry-run
```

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
