# gateway

Vitrindeki (lab.easlkad.live) bütün demoların önünde duran, Go ile yazılmış
küçük bir reverse proxy. Rate limit [throttle](../throttle) kütüphanesinden
geliyor. Çöken bir backend'i circuit breaker izole ediyor.

## Çalıştırma

```sh
go run ./cmd/gateway -config gateway.json          # başlat
go run ./cmd/gateway -config gateway.json -check   # yalnız config'i doğrula
```

Hatalı config ile servis başlamaz (çıkış kodu 2) ve bütün hatalar tek
seferde listelenir. SIGTERM gelince önce açık SSE akışları kapatılır,
istemciler yeniden bağlanır. Sonra bekleyen istekler bitene kadar
(`shutdown_timeout`) beklenir.

## Config (JSON)

Örnek: [`gateway.example.json`](gateway.example.json). Bilinmeyen alanlar hata
sayılır.

| Alan | Varsayılan | Anlamı |
|---|---|---|
| `listen` | — | Kendi `listen`'ı olmayan route'ların dinlendiği adresler |
| `admin` | kapalı | `/healthz` (ileride `/metrics`). Hiçbir zaman route dinleyicisi olamaz |
| `trusted_proxies` | yok | Başlıklarına güvenilen ağlar (CIDR). Yoksa her bağlantının karşı tarafı istemcidir |
| `client_ip_header` | yok | Güvenilir proxy'nin istemci adresini koyduğu başlık (`X-Real-IP`, `CF-Connecting-IP`) |
| `upstream_ip_header` | `X-Real-IP` | Gateway'in istemci adresini upstream'e ilettiği başlık |
| `server.read_header_timeout` | `5s` | Slowloris'e karşı |
| `server.body_read_timeout` | `15s` | Gövde damla damla gelirse `408` |
| `server.idle_timeout` | `60s` | |
| `server.shutdown_timeout` | `20s` | |
| `server.max_header_bytes` | `16384` | |
| `routes[].name` | — | Küçük harf, rakam, tire |
| `routes[].listen` | `listen` | Bu route'un dinleyicileri |
| `routes[].hosts` | hepsi | Boşsa route dinleyicisindeki her host'u alır (dinleyici başına en fazla bir tane) |
| `routes[].upstream` | — | `http://host:port`; yol öneki desteklenmez |
| `routes[].timeout` | `30s` | Upstream'in yanıt başlıklarını göndermesi için süre. Başlamış akışı kesmez |
| `routes[].max_body_bytes` | `1048576` | Aşılırsa `413` |
| `routes[].methods` | `GET, HEAD` | Diğerleri `405` + `Allow` |
| `routes[].max_conns` | `64` | Upstream'e en fazla bağlantı |
| `home` | yok | Hata sayfalarındaki marka linki |
| `ip_limit` | yok | İstemci adresi başına, bütün route'lar toplamında limit |
| `routes[].rate_limit` | yok | İstemci adresi başına, bu route'ta limit |
| `routes[].breaker.*` | açık | Aşağıya bakın |

**Limit nesnesi:** `{"algorithm", "rate", "per", "burst"}`, yani `per`
başına `rate` istek. `algorithm`: `token_bucket` (varsayılan),
`leaky_bucket`, `fixed_window`, `sliding_window`, `sliding_log`. `per`
varsayılanı `1s`. `burst` yalnız bucket algoritmalarında geçerlidir,
varsayılanı `rate`.

**Breaker nesnesi** (upstream başına, aynı upstream'i kullanan route'lar
aynı ayarı vermek zorunda):

| Alan | Varsayılan | Anlamı |
|---|---|---|
| `disabled` | `false` | |
| `window`, `min_requests`, `failure_ratio` | `10s`, `10`, `0.5` | Pencerede en az `min_requests` sonuç varsa ve oranı kadarı hataysa açılır |
| `open_for`, `max_open_for` | `15s`, `2m` | Açık kalma süresi. Her başarısız denemede ikiye katlanır |
| `count_5xx` | `false` | Upstream'in kendi 5xx'leri de hata sayılsın mı |
| `no_health_check` | `false` | |
| `health_path`, `health_interval`, `health_failures` | `/healthz`, `5s`, `3` | Üst üste `health_failures` başarısız kontrol olursa açılır |

**Eşleme:** istek hangi dinleyiciden geldiyse o dinleyicinin route'ları
arasında `Host`'a bakılır. Host küçük harfe çevrilir, port ve sondaki nokta
atılır. Eşleşme yoksa dinleyicinin `hosts`'suz route'u alır, o da yoksa
`404`. Yerelde her demo kendi portunda (`listen`), prod'da tek port ve
`hosts` kullanılır. `Host` başlığı upstream'e değişmeden gider, çünkü
demolar `Origin`'i onunla karşılaştırıyor.

## Proxy hijyeni

- Hop-by-hop başlıklar ve `Connection`'da adı geçenler upstream'e gitmez.
  `Upgrade` de gitmez, çünkü hiçbir demo WebSocket kullanmıyor.
- `X-Forwarded-For/Proto/Host` yalnız güvenilir proxy'den gelirse korunup
  uzatılır. Başka kaynaktan gelen sahte değerler atılır.
- İstemci adresi `throttlehttp.ClientAddr` ile çözülür. Gelen `X-Real-IP`,
  `CF-Connecting-IP`, `True-Client-IP` ve `X-Client-IP` silinir (harf
  büyüklüğüne bakılmadan), yerine çözülen adres `upstream_ip_header` ile
  konur.
- Upstream'in `Server` ve `X-Powered-By` başlıkları dışarı çıkmaz.
- `X-Request-ID`: gelen değer geçerliyse (en fazla 64 karakter,
  `[A-Za-z0-9._-]`) korunur, değilse üretilir. Upstream'e iletilir, yanıtta
  döner, hata sayfalarında yazar.
- SSE (`text/event-stream`) tamponlanmadan akar.
- Hata eşlemesi: upstream'e ulaşılamıyorsa `502`, zaman aşımı `504`, büyük
  gövde `413`, yavaş gövde `408`. Gateway'de panic olursa `500` döner,
  yanıt başlamışsa bağlantı kesilir.

## Koruma

- **Rate limit:** anahtar, `throttlehttp.ClientIP` ile çözülen istemci
  adresidir (IPv6'da /64). Önce route limitine, sonra `ip_limit`'e bakılır.
  Route'un reddettiği istek global hakkı harcamaz. `429` yanıtında,
  reddeden limitin `RateLimit-Limit/Remaining/Reset` ve `Retry-After`
  başlıkları olur. İzin verilen yanıtlara bu başlıklar eklenmez, böylece
  demoların kendi limit başlıkları olduğu gibi geçer. Store bellek içidir.
- **Circuit breaker:** closed → open → half-open. Varsayılan olarak yalnız
  gateway'in yanıt alamadığı durumlar hata sayılır (bağlantı hatası, zaman
  aşımı). Demolar bilerek 503 döndürüyor (relay'in bakım demosu, quorum ve
  throttle "busy"), bunlar sağlık hakkında bir şey söylemez. İstemcinin
  vazgeçtiği istekler ve gövde hataları sayılmaz. Açıkken istek upstream'e
  hiç gitmez, `503` ve `Retry-After` döner. Süre dolunca half-open olur ve
  sıradaki istek ya da sağlık kontrolü deneme yerine geçer. Başarılıysa
  closed, başarısızsa süre ikiye katlanır. Sağlık kontrolünün kendi HTTP
  istemcisi vardır, yoğun bir route onu bekletemez.
- **Hata sayfaları:** `Accept` içinde `text/html` varsa showcase temalı bir
  HTML sayfası döner (açık/koyu tema, CSP
  `default-src 'none'; style-src 'sha256-…'`). Diğer istekler düz metin
  alır. İkisinde de request ID ve varsa `Retry-After` yazar.

## Testler

```sh
go test ./...
go test -run '^$' -fuzz FuzzHandler ./internal/proxy        # uçtan uca, sahte başlıklar
go test -run '^$' -fuzz FuzzNormalizeHost ./internal/proxy
```

Race (Windows'taki gcc 64-bit değil, bu yüzden WSL Docker'da):

```sh
docker run --rm -v /mnt/d/Personal/gateway:/src/gateway -v /mnt/d/Personal/throttle:/src/throttle \
  -w /src/gateway golang:1.27.2 go test -race ./...
```
