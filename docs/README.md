# Documentación de goIVR

Índice de la carpeta `docs/`. El [README principal](../README.md) es la portada;
aquí está el detalle.

| Documento | Para quién | Qué contiene |
| --- | --- | --- |
| [instalacion.md](instalacion.md) | Quien despliega | Compilación, cross-compilación, `systemd`, permisos, ubicación de la base de datos |
| [comandos.md](comandos.md) | Quien opera la CLI | Tabla maestra de los 12 comandos, lectura vs escritura y recetas |
| [uso.md](uso.md) | Quien opera la CLI | Flags globales y de cada comando, formatos CSV de entrada y salida |
| [configuracion.md](configuracion.md) | Quien administra Asterisk | `manager.conf`, `extensions.conf`, códecs, prefijo de ruta, payload del webhook |
| [arquitectura.md](arquitectura.md) | Quien mantiene el código | Paquetes, correlador AMI, estados del lead, esquema SQLite, cola durable |
| [operacion.md](operacion.md) | Quien dimensiona y escala | CPS y canales, WAL, reintentos, rotación de secretos, integración con Vicidial |
| [pruebas.md](pruebas.md) | Quien valida | Tests unitarios, smoke sin Asterisk, end-to-end y pruebas de resiliencia |
| [solucion-problemas.md](solucion-problemas.md) | Quien está en un incidente | Tabla síntoma/causa/acción, diagnóstico de Asterisk, consultas SQL, FAQ |

## Configuración de ejemplo

En [`asterisk/`](asterisk/) están los tres ficheros de referencia listos para copiar:

- [`asterisk/manager.conf`](asterisk/manager.conf) — usuario AMI con `write = originate` y `read = all`, más una variante endurecida con `eventfilter`.
- [`asterisk/extensions.conf`](asterisk/extensions.conf) — dialplan de la campaña, el contrato que goivr espera (`Set(MARCA_UNO=1)`).
- [`asterisk/trunks.conf`](asterisk/trunks.conf) — troncal de salida (carrier) para chan_sip, PJSIP e IAX2, con auth por IP y variante digest.

## Fuera de esta carpeta

- [`../internal/store/schema.sql`](../internal/store/schema.sql) — DDL completo y comentado, fuente de verdad del esquema.
- [`../README.md`](../README.md) — portada y quickstart.
