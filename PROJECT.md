# gateway — Vitrinin önündeki API gateway (throttle çekirdekli)

> Bu dosya projenin tek kaynak belgesidir. Her oturumda önce bunu, sonra `NOTES.md`'yi oku ve kaldığın yerden devam et.

## Sıra ve bağlam
Vitrin (`D:\Personal\showcase`, lab.easlkad.live) için ikinci proje grubunun **1.'si**. Sıra: **gateway → pulse → (3. proje sonra belirlenecek)**. İlk grup (relay → throttle → quorum) 2026-10-18'de yerelde bitti.

Bu, showcase PROJECT.md Aşama 5'teki **"Gateway ve rate limiter"** motorudur. Rate limiting **`D:\Personal\throttle`** kütüphanesi ile yapılır (`throttle`, `throttlehttp`), yeniden yazılmaz. Kütüphanede eksik bir şey çıkarsa throttle'a küçük, testli bir ekleme yapılır ve throttle'da ayrı commit atılır.

**Yerel kalır:** push, GitHub repo ve Coolify/deploy kullanıcıdadır. Bitti kriteri yerelde sağlanır.

## Amaç
Tüm demoların önünde tek bir giriş noktası olan, Go ile yazılmış küçük bir reverse proxy. Görevleri: yönlendirme, IP ve route başına rate limit, circuit breaker, istek logları, metrikler ve canlı bir trafik paneli.

Mülakat cümlesi: "Sitemdeki bütün demolar kendi yazdığım gateway'in arkasında çalışıyor. Rate limit kendi kütüphanemden geliyor, çöken bir backend'i circuit breaker izole ediyor ve trafiği canlı panelden izleyebilirsiniz."

## Kapsam (ilk sürüm)
- **Yönlendirme:** `Host` başlığına göre route → upstream eşlemesi (`httputil.ReverseProxy`). Route başına timeout, gövde boyutu limiti ve izinli metotlar. Yerelde host yerine dinlenen porta göre eşleme de desteklenir (bkz. Kararlar).
- **Proxy hijyeni:** hop-by-hop başlıkları temizlenir. `X-Forwarded-*` başlıkları yalnız güvenilir proxy'den gelirse korunur. Upstream'in iç başlıkları (`Server` vb.) dışarı sızmaz. SSE ve streaming yanıtlar bozulmaz (conveyor ve quorum panelleri). WebSocket yalnız bir demo gerçekten kullanıyorsa desteklenir.
- **İstemci IP'si:** `throttlehttp.ClientIP` ile, yalnız güvenilir proxy'den gelen `CF-Connecting-IP` / `X-Real-IP` kabul edilir. Varsayılan güvenli: başlığa körü körüne güvenilmez.
- **Rate limit:** route başına politika (algoritma + oran + burst) ve global bir IP limiti. 429 yanıtında `RateLimit-*` ve `Retry-After` başlıkları gönderilir. Store bellek içidir (tek instance). pgstore ile birden fazla instance kapsam dışı ama tasarım engellemez.
- **Circuit breaker:** upstream başına closed → open → half-open. Hem pasif (5xx ve timeout oranı) hem aktif (periyodik `/healthz`) çalışır. Açıkken hemen 503 ve showcase temasıyla düzgün bir hata sayfası döner (`Retry-After` ile).
- **Sertleştirme:** `ReadHeaderTimeout`, idle timeout, başlık boyutu limiti (slowloris'e karşı), upstream bağlantı havuzu limitleri, panic recovery, graceful shutdown (SIGTERM'de bekleyen istekler biter).
- **İstek kimliği:** gelen geçerli bir `X-Request-ID` varsa korunur, yoksa üretilir. Upstream'e iletilir ve yanıtta döner. İleride dağıtık izleme (trace) için zemin olur.
- **Access log:** `log/slog` ile JSON: route, metot, yol şablonu, durum, süre, bayt, request ID, limit/breaker kararı. **IP loglanmaz** (gerekirse günlük değişen tuzla hash'lenir; plan aşamasında karar).
- **Metrikler:** ayrı bir admin portunda Prometheus formatında `/metrics` (edge'e açılmaz). Route başına istek sayısı, durum sınıfları, gecikme histogramı, 429 sayısı ve breaker durumu.
- **Config:** tek bir dosya (format plan aşamasında: JSON ya da TOML, bağımlılık minimum). Başlangıçta doğrulanır; hatalı config ile servis başlamaz. Hot reload (SIGHUP) opsiyoneldir, plan aşamasında karar verilir.

## Mimari
- Go modülü `github.com/Easlkad/gateway`, `D:\Personal\gateway`. throttle'a `replace ../throttle` ile bağlanır (relay'in conveyor'a bağlandığı gibi).
- Paketler (öneri): `config`, `proxy` (yönlendirme + hijyen), `limit` (throttle sarmalayıcı), `breaker`, `obs` (log + metrik + panel için halka tampon), `web` (panel), `cmd/gateway`.
- Panel: Go `html/template` + küçük vanilla JS, showcase tema/CSS'iyle uyumlu, CSP sıkı (diğer demolar gibi).
- Testler: `httptest` upstream'leri, sahte saat (breaker ve limit), race, gerçek SSE akışı, bozuk/yavaş upstream senaryoları. Proxy üzerinde hedefli fuzz (başlık/Host ayrıştırma).

## Kararlar (plan aşamasında kullanıcıya sor)
1. **Yerel yönlendirme:** Yerelde her demo ayrı `localhost:808x` portundan açılıyor. Öneri: gateway birden fazla porttan dinler ve config'te route `listen` ile de eşleşir. Alternatif: edge `Host` başlığını `relay.localhost` gibi yeniden yazar, ama bu demoların origin/CSRF kontrollerini bozabilir.
2. **Config formatı:** JSON (sıfır bağımlılık) ya da TOML.
3. **IP gizliliği:** hiç loglamamak ya da günlük tuzla hash'lemek (ikincisi "tek IP'den saldırı" analizine izin verir).
4. **Panelin yeri:** ayrı `gateway.easlkad.live` mi, yoksa sitenin içinde `/traffic` mı. Öneri: ayrı alan adı, diğer demolarla tutarlı.
5. **Demoların kendi limitleri:** throttle/relay/quorum kendi middleware'lerini koruyor mu (savunma derinliği, öneri bu), yoksa limit tamamen gateway'e mi taşınıyor.

## Vitrin demosu
- `gateway.easlkad.live` (deploy kullanıcıda): **canlı trafik paneli**. Route başına RPS, durum dağılımı, p50/p95 gecikme, 429 sayısı ve breaker durumu (closed/open/half-open) görünür. Yalnız toplu sayılar gösterilir, IP ya da tam URL yoktur.
- "Kendini dene" bölümü: ziyaretçi panelden yalnız gateway'in kendi demo route'una (`/demo/echo` gibi) istek patlaması gönderip kendi 429'unu ve başlıkları görür. Gerçek demolara yük bindirilmez.
- Breaker gösterimi: gateway'in içinde yalnız demo amaçlı, kasıtlı bozulabilen bir **kanarya upstream** vardır. Ziyaretçi onu bozunca (global cooldown ile) breaker açılır, sonra half-open ve closed'a döner. Gerçek demolar etkilenmez.
- **Topoloji değişikliği:** gateway bütün demoların önüne geçer. Yerelde edge (nginx) → gateway → servisler. Prod'da Traefik tüm lab alan adlarını gateway'e yönlendirir, gateway de `Host`'a göre dağıtır.
- showcase compose'a servis olarak eklenir: `showcase-lab` internal ağ, `<<: *hardening`, CPU/bellek/pids limitli, internete erişim yok. Admin portu edge'e açılmaz. Site kartı + proje sayfası. Yerel panel portu **8087**.
- **Regresyon şartı:** mevcut tüm `scripts/check-*.mjs` tarayıcı testleri ve `verify.sh` gateway üzerinden geçmeli (SSE, cooldown, origin kontrolleri, IP başına limitler bozulmamalı).

## Çalışma şekli
- Kodu agent yazar. Kullanıcı kod yazmaz ama kararlara hakim olmak ister. Önemli tasarım kararlarında kısa seçenek + öneri sun, **kullanıcının yanıtını bekle**.
- Her aşamanın sonunda kullanıcıya **Türkçe ve kısa** özet: ne yapıldı, kararlar ve nedenleri, nasıl test edildi.
- Her aşama sonunda `NOTES.md`'yi güncelle. Token tasarrufu önemli.
- Git: `D:\Personal` altında kimlik otomatik `Easlkad`. Yerel commit serbest; **push, remote ve deploy yalnız kullanıcı isterse**, sadece `git@github-personal:Easlkad/...`.
- **Sunucu (`barkan`) salt okunur** (bkz. showcase PROJECT.md). Deploy kullanıcıda.

## Aşamalar
1. **Çekirdek proxy:** config + doğrulama, Host/port yönlendirmesi, timeout'lar, proxy hijyeni, request ID, SSE/streaming, graceful shutdown, sertleştirme. Testler: httptest upstream'leri, race, fuzz.
2. **Koruma:** throttle entegrasyonu (route + global IP politikası, güvenilir proxy), gövde/başlık limitleri, circuit breaker (pasif + aktif sağlık kontrolü, sahte saatle testler), tema uyumlu hata sayfaları.
3. **Gözlem + panel:** slog access log, admin portunda `/metrics`, bellek içi zaman serisi (halka tampon), canlı trafik paneli, "kendini dene" ve kanarya.
4. **Vitrin entegrasyonu:** gateway'i compose'da tüm demoların önüne almak, edge → gateway, izolasyon testleri, tüm mevcut tarayıcı testlerinin gateway üzerinden geçmesi, `check-gateway.mjs`, site kartı/proje sayfası. Adımlar: showcase PROJECT.md → "Yeni demo ekleme (kontrol listesi)"; yerel port **8087**. **Deploy notu** (NOTES.md): Coolify'da hangi alan adlarının gateway servisine taşınacağı, Cloudflare WAF/rate limit kurallarının gevşetilip gevşetilmeyeceği, yeni build context (`../throttle`, `../gateway`), toplam bellek limiti.
- **Bitti:** tüm demolar yerelde gateway üzerinden çalışıyor ve testleri geçiyor. Ziyaretçi panelden canlı trafiği, kendi 429'unu ve kanaryada breaker'ın açılıp kapanmasını görebiliyor.

## Kapsam dışı
- Kimlik doğrulama/API anahtarları, kullanıcı hesapları.
- TLS sonlandırma (Cloudflare + Traefik yapıyor).
- Çok instance'lı dağıtık limit (pgstore ile ileride), servis keşfi, dinamik upstream ekleme API'si.
- Tam dağıtık izleme (trace): request ID zemini hazırlanır, gerisi ayrı proje.
