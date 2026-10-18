# NOTES — gateway

## Durum (2026-10-18)
**Aşama 1 ve 2 bitti.** Sıradaki: Aşama 3 (slog access log, admin `/metrics`, halka tampon, canlı panel, "kendini dene", kanarya). Spec: `PROJECT.md`.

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
  - `responseWriter` (status/bytes, `Unwrap`) Aşama 3'te access log için hazır. `fail()` düz metin. Aşama 2'de tema uyumlu hale gelecek.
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
