# NOTES — gateway

## Durum (2026-10-18)
**Aşama 1–4 bitti; proje yerelde tamam** (bitti kriteri sağlandı). Deploy kullanıcıda. Sıradaki proje: pulse (showcase ikinci grup). Spec: `PROJECT.md`.

## settle için ekleme (2026-10-19)
- `routes[].key_limit` (`header` + limit nesnesi): başlık değerinin SHA-256 özetine göre route limiti, adres limitlerinden önce bakılır; başlıksız istekler yalnız adres limitlerine tabi. Metrik `policy="key"`. Test `TestKeyLimit` (tek key iki adres, iki key tek adres, reddin adres hakkını harcamaması, başlıksız istek, başka route etkilenmez) + config doğrulaması; mutasyon (adrese göre sayma) yakalandı. settle Aşama 6 (Karar 4) için.

## Aşama 4 — ne var (ayrıntı + deploy notu: showcase `NOTES.md` → "gateway — bitti")
- Kararlar (kullanıcı onayladı, hepsi öneri yönünde): iki config imajda (showcase `deploy/gateway.json` Host, `deploy/gateway.local.json` port; build'de `-check`, verify'da jq ile politika eşitliği); admin `:9087` yalnız lab ağında; gateway'de yalnız global IP limiti 20/sn burst 200 (+ panel limitleri), demolar kendi limitlerini korur; Cloudflare kuralları olduğu gibi.
- Bu repoda kod değişikliği yok. Gateway showcase'te `cmd/gateway/Dockerfile` ile build edilir (gateway + throttle yan yana, `gateway.example.json` config testi için kopyalanır).
- Edge (nginx/Traefik) → yalnız gateway → demolar. Demolar `X-Real-IP`'yi gateway'den okur.
- Doğrulama: showcase tam `verify.sh` + altı tarayıcı testi gateway üzerinden geçti; verify'da jobradar durdurulunca gerçek breaker açılıp kapanıyor.
- Toplam showcase bellek limiti 1760 MB.

## Aşama 3 — ne var
- Kararlar (kullanıcı onayladı, hepsi öneri yönünde): `/metrics` elle yazılmış Prometheus metni (bağımlılık yok); panel 1 sn polling (SSE değil); kanarya süreç içi `RoundTripper` (ayrı container yok); config'te üst düzey `panel` bloğu.
- `internal/obs`: `Observer` (`proxy.New` kurar, `gw.Observer()`). `Record(Entry)` hem JSON access log satırı yazar hem sayar. Route başına 300 sn halka tampon (5 tür: ok/4xx/5xx/limited/breaker + histogram) ve baştan beri sayaçlar (metrik). Gecikme = TTFB; limit/breaker retleri ölçülmez. p50/p95 aynı 13 kovadan interpolasyonla. Breaker değişimlerinin son 20'si (`BreakerChange`, onChange'den). IP: günlük, yalnız bellekte duran anahtarla HMAC (16 hex). `PathTemplate` query'yi atar, ID gibi parçalar `:id` olur (hex için en az bir rakam şartı: "facade" kelimesi kalsın).
- `internal/canary`: `Break()` global cooldown, `State()`, `RoundTrip` (bozuksa `ErrBroken`, sağlıklıysa 0–8 ms gecikmeyle 200; `/healthz` "ok"). Sahte saatle çalışır.
- `proxy`: `lookup(r)` önce host, sonra route'un `paths` haritası (tam yol) → panel host'unda `/demo/echo` ve `/demo/canary` ayrı route'lar (ayrı limit, ayrı metrik satırı). `route.local` = upstream yerine yerel handler (panel, echo); bunlarda `RateLimit-*` izinli yanıtta da set edilir (`limit.Decision.Result` artık izinli durumda ilk politikanın sonucu). Kanarya upstream'i `g.upstreams["canary"]` (URL ile değil, paylaşılamasın), sağlık kontrolü kanaryanın kendi transport'uyla. `observe` recover'dan sonra çalışır; yazılmamış yanıt 200, istemci gitmişse 499.
- `internal/web`: sayfa + `/static/*` (hash'li sürüm, bilinmeyen dosya → temalı 404) + `GET /api/stats?since=` + `POST /demo/canary/break` (Sec-Fetch-Site/Origin kontrolü). CSP throttle demosuyla aynı. JS: canvas yığılmış çubuklar, dar ekranda çubuk ≥ 2 px olacak kadar saniye gösterir.
- Kanarya breaker varsayılanı: min 4, open 5s → max 10s (önce 20s idi; döngü ~37 sn sürüyordu, 10s ile ~25–30 sn), sağlık 2s×2. Breaker kapatılamaz (config hatası).
- Testler: obs (snapshot/since/halka taşması, quantile, olay sınırı, log satırı + IP/query sızmıyor + gün değişince hash değişiyor, metrik metni), canary (bozma/cooldown/iyileşme), config (panel varsayılanları + 9 hatalı durum), web (`Describe`), proxy (log+metrik uçtan uca, panel: CSP, echo 429 + azalan Remaining, host dışı `/demo/echo` normal route'a gider, cross-origin bozma 403; kanarya sahte saatle tam döngü: 502×3 → 503 → başarısız probe → 503 (10s) → iyileşince closed, olay listesi ve metrikler). Race `-count=3` temiz, FuzzHandler 30s, FuzzPathTemplate 20s temiz. `scripts/check-panel.mjs` (Chrome CDP) yerel binary'ye karşı geçti; 400 px ve masaüstü taşma yok.
- Yerel deneme: scratchpad'de `listen 127.0.0.1:18080` + `panel.listen 127.0.0.1:18087` + ölü bir route ile çalıştırıldı; tam breaker döngüsü ve `/metrics` gözle kontrol edildi.

## Aşama 2 — ne var
- `internal/limit`: `New(config.Limit)` ile beş throttle algoritmasından bellek içi limiter. `Check(ctx, key, policies...)` sırayla sorar ve ilk retteste durur (route → ip). Böylece reddedilen istek sonraki limiti harcamaz. `Decision.Denied.Name` ("route"/"ip") Aşama 3 log/metrik için hazır. Hata olursa fail-open.
  - Neden throttlehttp.Middleware değil: iki kez takılınca içteki `RateLimit-*` dıştakinin üstüne yazıyordu. Başlıklar yalnız 429'da set edilir, çünkü izinli yanıtlarda demoların kendi başlıklarıyla `Add` yüzünden çiftlenirdi (test var).
- `internal/breaker`: saf durum makinesi, `throttle.Clock` (testte `throttletest.Clock`). 10 dilimli kayan pencere. `gen` sayacı eski durumdan gelen geç sonuçları atar. Half-open'da tek deneme yapılır, `Ignore` slotu boşaltır. Sağlık kontrolü half-open'da deneme yerine geçer. Open süresi açıkken sağlık kontrolüyle kısalmaz (onaylanan öneriden küçük sapma: flapping'i önlüyor). `onChange` kilit dışında çağrılır.
- `proxy`: upstream başına `upstream{breaker}`, route'lar paylaşır (config aynı ayarı zorunlu tutar). Sıra: metot → boyut → limit → leaky wait → breaker → proxy. Sonuçlar: `modifyResponse` Success (`count_5xx` varsa 5xx Failure). `proxyError`'da gövde hatası ya da istemci gitmişse Ignore (defer), değilse Failure. Sağlık döngüsünün kendi `http.Client`'ı var, `Close()` döngüleri durdurur. `proxy.WithClock` seçeneği var.
- `page.go`: `g.fail` `Accept: text/html` ise temalı HTML döner, CSP stil hash'i init'te hesaplanır. Değilse düz metin. `home` config alanı marka linki olur.
- Testler: breaker birim (sahte saat: oran, kayan pencere, backoff/reset, eski sonuç, sağlık, eşzamanlı), limit (5 algoritma, leaky wait, sıra, başlıklar), config (+9 hatalı durum), proxy (429 + başlıklar, ip_limit route reddini saymıyor, güvenilir proxy anahtarı ve /64, demo başlıkları geçiyor, demo 503'ü breaker açmıyor, count_5xx aç/kapa, ulaşılamayan upstream, istemci iptali saymıyor, sağlık kontrolüyle aç/kapa, HTML sayfa + CSP hash eşleşmesi). Race `-count=3` temiz, FuzzHandler 30s temiz. Fuzz config'inde breaker kapalı: yük altında 502 → breaker 503 doğru davranış ama fuzz'un konusu değil.
- Race komutu (Git Bash yolları bozuyor, PowerShell'den): `wsl -e docker run --rm -v /mnt/d/Personal:/src -v gomodcache:/go/pkg/mod -w /src/gateway golang:1.27.2 go test -race -count=3 ./...`
- Aşama 4'e not: gateway limitleri demolarınkinden gevşek olmalı (dış kalkan). Değerler compose config'inde, tarayıcı testlerine göre ayarlanacak.

## Aşama 1 — ne var
- `internal/config`: JSON, katı decode, varsayılanlar, tüm hatalar `errors.Join` ile tek seferde. Dinleyici başına host sahipliği + tek catch-all kontrolü. `ValidHost` proxy ile ortak.
- `internal/proxy`: `New(cfg, log)`, `Listeners()`, `Handler(listen)`, `Drain()`, `Close()`. Route başına ayrı `http.Transport` (`ResponseHeaderTimeout` = route timeout, `MaxConnsPerHost`, `DisableCompression`). `httputil.ReverseProxy` + `Rewrite`.
  - Gövde: `MaxBytesReader` + `ResponseController.SetReadDeadline`. EOF'ta deadline kalkar. Hatada deadline `now` yapılır, çünkü net/http kırık gövdenin kalanını okumaya çalışıyor ve deadline yoksa sonsuza kadar asılıyordu (test bunu yakaladı).
  - Drain: SSE yanıtları `ModifyResponse`'ta kayda girer. `Drain()` context'leri iptal eder, ReverseProxy `ErrAbortHandler` ile bağlantıyı keser. Drain sonrası başlayan akış hemen kesilir.
  - `responseWriter` (status/bytes/wroteAt, limit/breaker kararı, `Unwrap`).
  - Fuzz bulgusu: `Header.Del` yalnız kanonik anahtarı siliyor. İstemci IP başlıkları artık `EqualFold` ile siliniyor.
- `cmd/gateway`: `-config`, `-check`. Önce bütün adresler bind edilir, sonra servis başlar. Admin: `GET /healthz`. SIGTERM → Drain → Shutdown (timeout'ta Close).
- Testler: config tablosu (24 hatalı durum + toplu hata), proxy uçtan uca (güvenilmeyen/güvenilir peer başlıkları, hop-by-hop, Server sızıntısı, routing, 405/413 (bildirilen + chunked), 408 slowloris gövde, 502/504, request ID, SSE tamponsuz + Drain, graceful shutdown), recover, 2 fuzz. Race temiz (Docker, `-count=3`). Binary duman testi Docker'da yapıldı (200/502/404, bad config exit 2, SIGTERM exit 0).

## Kararlar (kullanıcı 2026-10-18'de onayladı, hepsi öneri yönünde)
1. **Yerel yönlendirme:** gateway birden fazla porttan dinler; route `listen` ve/veya `hosts` ile eşleşir. Host başlığı değişmez (relay/quorum/impact Origin==Host kontrolü yapıyor).
2. **Config:** JSON, `DisallowUnknownFields` ile katı; hatalı config ile servis başlamaz. Hot reload (SIGHUP) ilk sürümde yok (container restart + graceful shutdown).
3. **IP gizliliği:** access log'da günlük değişen, yalnız bellekte duran tuzla HMAC'in kısa hali. Gerçek IP hiçbir yere yazılmaz.
4. **Panel:** ayrı `gateway.easlkad.live`, yerelde `:8087`.
5. **Demo limitleri korunur** (savunma derinliği). Demolar gateway'i güvenilir proxy olarak tanır, `X-Real-IP`'yi ondan alır.
- WebSocket yok: hiçbir demo kullanmıyor (kontrol edildi). `Upgrade` başlığı upstream'e iletilmez.
- throttle'a `throttlehttp.ClientAddr` eklendi (throttle commit `16e14ad`): gateway upstream'e tam adresi iletir, `ClientIP` anahtarı (/64) aynı güven kurallarıyla çözülür.
- Race: Windows gcc 64-bit değil → WSL Docker `golang:1.27.2` içinde.
