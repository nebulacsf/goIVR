# Uso rápido

## Nivel 1 - CLI completa contra SQLite, sin Asterisk (2 min)

```bash
make

printf 'phone,name\n+34 600 111 222,Ana\n+34 600 111 333,Bob\n600111444,Carol\nbad-row,Dave\n' > leads.csv

./goivr init
./goivr import --campaign promo --file leads.csv --create
./goivr import --campaign promo --file leads.csv   # 0 insertados: dedupe
./goivr status --campaign promo
./goivr export --campaign promo --out /tmp/all.csv
./goivr setup --campaign promo --trunk PJSIP/troncal --cps 5
./goivr campaigns                                  # CONFIGURED=yes
```

Verifica la persistencia directamente, que es donde se ve si el esquema y los índices están bien:

```bash
sqlite3 ./goivr.db "SELECT id,name FROM campaigns;"
sqlite3 ./goivr.db "SELECT state,COUNT(*) FROM leads GROUP BY state;"
sqlite3 ./goivr.db "SELECT phone,name FROM leads WHERE state='PENDING' ORDER BY id LIMIT 5;"
sqlite3 ./goivr.db "EXPLAIN QUERY PLAN SELECT id FROM leads WHERE campaign_id=1 AND state='PENDING' ORDER BY id LIMIT 20;"
```

El último comando debe decir `USING INDEX idx_leads_campaign_state`.

## Nivel 2 — Asterisk real (o en Docker)

**3.1 Preparar el PBX**

Copia los dos ejemplos del repo y ajusta el secreto:

```bash
sudo cp docs/asterisk/manager.conf /etc/asterisk/manager.conf.d/goivr.conf   # o fusiónalo a mano
sudo cp docs/asterisk/extensions.conf /etc/asterisk/extensions.conf.d/goivr.conf
# pon tu audio: /var/lib/asterisk/sounds/es/mensaje_marca1.gsm
sudo asterisk -rx "manager reload" && sudo asterisk -rx "dialplan reload"
sudo asterisk -rx "manager show user goivr"     # debe mostrar read=all write=originate
```

Comprobación de que AMI responde antes de tocar Go:

```bash
nc 127.0.0.1 5038
Action: Login
Username: goivr
Secret: 1102
Events: on

# debe responder: Response: Success / Message: Authentication accepted
```

Si usas Docker, cualquier imagen de Asterisk (p. ej. `andrius/asterisk`) sirve publicando `5038` y `5060`, con esos dos ficheros montados en `/etc/asterisk/`.

**3.2 Webhook de prueba**

```bash
python3 -c '
from http.server import BaseHTTPRequestHandler, HTTPServer
class H(BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get("Content-Length", 0))
        print("WEBHOOK:", self.rfile.read(n).decode(), flush=True)
        self.send_response(200); self.end_headers()
HTTPServer(("127.0.0.1", 8080), H).serve_forever()'
```

**3.3 Prueba end-to-end real** (trunk real + tu móvil)

```bash
./goivr setup \
  --campaign promo-test1 \
  --trunk SIP/Concentratrunk3 \
  --context ivr-marca1 \
  --exten s \
  --cps 1 \
  --max-channels 1 \
  --webhook http://127.0.0.1:8080/leads \
  --number-prefix 69 \
  --ami-host 127.0.0.1 --ami-port 5038 --ami-user goivr \
  --ami-secret 'cambialo'

./goivr run --campaign promo-test1      # revisa el resumen y escribe y
```

Contesta y pulsa `1`. En los logs debes ver las transiciones de ese lead —
`dialer: lead state` con `state=DIALING`, `RINGING`, `IN_CALL` e `INTERESTED_1`,
más `dialer: lead pressed 1`; en el listener, el JSON
`{"campaign_id":1,"lead_id":1,"phone":"+34600111222","state":"INTERESTED_1",...}`.
Con `--debug` se añaden el rastro AMI y `webhook: delivered`. Cierra con Ctrl-C y
comprueba `./goivr status --campaign prueba`.
