# قرارداد Clipboard برای User Effects

این قرارداد میان Pealayer و PCController از سند بومی `effects.json` استفاده می‌کند. کتابخانهٔ سخت‌افزاری متعلق به هماهنگ‌کنندهٔ PCController است. افکت‌های صوتی محلی Pealayer، پروژه‌ها و فایل رسانه‌ای بخشی از این سند نیستند.

## ساختار سند

ریشهٔ JSON یک object با آرایهٔ الزامی `effects` و object اختیاری `groups` است. نمونهٔ مستقل `infernal-cinema-effects.json` در آزمون‌های هر دو مخزن قرار دارد. برای دستهٔ سینما، `"category": "Infernal Cinema"` را در هر عضو و `"groups": {"Infernal Cinema": {}}` را در ریشه قرار دهید. هر group یک رکورد بومی با کلید نام دسته و فیلد اختیاری `icon` است.

از JSON معتبر و بدون Markdown، توضیح خارج از سند، یا فیلد ابداعی استفاده کنید. هر payload حداقل یک افکت داشته باشد و باید در سقف درخواست ۲ MiB جای بگیرد.

### فیلدهای عمومی هر افکت

| فیلد | نوع و قاعده |
|---|---|
| `id` | string الزامی. برای sequence عدد دهدهی به شکل رشتهٔ `"0"` تا `"255"`. برای strip-stream شناسهٔ پایدار ۱ تا ۶۴ کاراکتر انگلیسی کوچک، رقم، نقطه، خط اتصال یا زیرخط |
| `name` | string الزامی با ۱ تا ۶۴ بایت ASCII قابل چاپ |
| `kind` | `sequence` یا `strip-stream` |
| `engine` | برای sequence یکی از `auto`، `host` یا `mcu`. پیش‌فرض `auto`. برای strip-stream فقط `host` |
| `category` | string اختیاری تا ۶۴ بایت ASCII قابل چاپ |
| `description` | string اختیاری تا ۲۵۶ بایت ASCII قابل چاپ |
| `icon`, `group_icon` | string اختیاری تا ۶۴ بایت ASCII قابل چاپ |
| `reference` | اختیاری. در صورت حضور برابر `effect:<id>` |
| `editable` | boolean خروجی کاتالوگ. Import همیشه افکت جدید قابل ویرایش می‌سازد |
| `duration_ms`, `base_duration_ms` | integer نامنفی. برای sequence از زمان‌بندی واقعی محاسبه می‌شوند. `duration_ms` برای strip-stream مدت اجرای پیش‌فرض است |

### Timed Sequence

`steps` آرایه‌ای از فرمان‌های بومی با ترتیب غیرنزولی `at_us` است. یک sequence خالی به‌عنوان پیش‌نویس قابل ویرایش معتبر است. ترتیب نقاط هم‌زمان حفظ می‌شود. در متن تولیدی بهتر است `at_us` و مقادیر صفر مهم را صریح بنویسید.

| فیلد | واحد و قاعده |
|---|---|
| `at_us` | integer میکروثانیه از شروع افکت، ۰ تا ۲۱۴۷۴۸۳۶۴۷ |
| `kind` | نوع فرمان الزامی از فهرست زیر |
| `target`, `value` | integer. شمارهٔ کانال و مقدار طبق نوع فرمان |
| `duration_ms` | integer میلی‌ثانیه، ۰ تا ۶۵۵۳۵. برای motion و relay فعال، مقدار مثبت یک توقف یا release در پایان ایجاد می‌کند |
| `repeat_count` | integer ۱ تا ۱۰۰۰، اگر غایب باشد ۱ |
| `repeat_interval_ms` | integer میلی‌ثانیه start-to-start از ۰ تا ۳۶۰۰۰۰۰، صفر برای step برابر duration یا ۱ms برای فرمان لحظه‌ای |
| `to_value` | integer ۰ تا ۴۰۹۵، مقصد ramp برای PWM با duration مثبت |
| `red`, `green`, `blue`, `brightness` | integer ۰ تا ۲۵۵ |
| `to_red`, `to_green`, `to_blue`, `to_brightness` | integer ۰ تا ۲۵۵، مقصد transition نور با duration مثبت |
| `easing` | `linear`، `ease-in`، `ease-out` یا `ease-in-out` |
| `sample_rate_hz` | integer ۰ تا ۶۰، صفر پیش‌فرض native |
| `action_ids` | آرایهٔ اختیاری حداکثر ۸ شناسهٔ معنایی. مقدار و کانال فرمان باید با شناسه هم‌خوان باشند |

فرمان‌های اصلی:

- `motion` یا `side` با `target` برابر ۰ برای A یا ۱ برای B و `value` برابر ۰ stop، ۱ up یا ۲ down. شناسه‌های متناظر `seat.a.up`، `seat.b.down`، `seat.a.stop` و ... هستند. هر حرکت باید توقف صریح یا حاصل duration داشته باشد و تغییر جهت بدون توقف یا حرکت متداخل رد می‌شود. سقف مدت یک حرکت پیوسته ۶۵۵۳۵ms است که از نوع بومی مدت گرفته شده و حد فیزیکی صندلی باید توسط پروفایل و interlock زمان اجرا تأیید شود.
- `relay` با `target` صفرمبنا ۰ تا ۷ و `value` ۰ یا ۱. شناسهٔ معنایی یک‌مبنا است، مثلاً `target:4,value:1` متناظر `relay.5.on` است. کانال‌های ۰ تا ۳ در حالت cinema برای seat رزرو هستند و relay مستقیم آن‌ها به پروفایل صریح `ordinary-relays` نیاز دارد.
- `relay-mask` با `target:0` و ماسک `value` از ۰ تا ۲۵۵. بیت‌های motion فعال به پروفایل مشخص نیاز دارند. `relays-off` و `pwm-off` با target و value صفر، همهٔ منابع متناظر را خاموش می‌کنند.
- `pwm` یا `mosfet` با `target` صفرمبنا ۰ تا ۱۵ و `value`/`to_value` از ۰ تا ۴۰۹۵. استفاده از `pwm.N.set`، `pwm.N.on` یا `pwm.N.off` فقط مطابق مقدار واقعی مجاز است. درصد واحد JSON این فیلد نیست.
- `rgb` یا `status-led` با فیلدهای رنگ و brightness، و `addressable` یا `ws2812` با همان فیلدها و `target` صفرمبنا ۰ تا ۹۹ یا ۲۵۵ برای همهٔ پیکسل‌ها. فرمان پیکسل `engine:host` یا `auto` می‌خواهد.
- سایر فیلدهای بومی برای `beep`/`buzzer`/`tone` شامل `frequency_hz` (صفر یا ۲۰ تا ۲۰۰۰۰) و `duration_ms` مثبت هستند. `display`/`message` از `text` تا ۴۰ بایت، `destination` (`segments`، `lcd`، `both`) و `duration_ms` استفاده می‌کند. `rf`/`radio` از `code`، `bits` (۱ تا ۳۲)، `protocol` (۱ تا ۱۲)، `pulse_us` و `menu`/`menu-action` از `target` استفاده می‌کنند. اعتبارسنجی encode بومی نیز اعمال می‌شود. فرمان‌های `raw`/`opcode` با وجود حضور در schema عمومی افکت، در این مسیر clipboard پذیرفته نمی‌شوند زیرا اعتبارسنجی نگاشت و تداخل انجام‌پذیر نیست.

تکرار کل sequence با `repeat_count` و `repeat_interval_ms` در سطح افکت انجام می‌شود. فاصلهٔ صریح نمی‌تواند از طول کامل تکرارهای داخلی کمتر باشد. صفر یعنی طول کامل پایه و اگر طول پایه صفر باشد و count بیشتر از ۱، فاصلهٔ صریح مثبت لازم است. طول کل و زمان گسترش‌یافته <= ۲۱۴۷۴۸۳۶۴۷µs و تعداد فرمان‌های گسترش‌یافته <= ۶۵۵۳۵ است. برای MCU سقف استریم بومی ۶۵۵۳۵ بایت نیز اعمال می‌شود. فرمان‌های مستقل روی کانال‌های جداگانه می‌توانند هم‌زمان باشند. بازه‌های هم‌پوشان روی یک منبع فیزیکی و مقادیر متناقض در یک زمان رد می‌شوند. release و start متعاقب روی مرز بومی مجاز هستند.

`properties` اختیاری و فقط برای sequence است. کلیدهای مجاز `color` (رنگ بومی یا `#RRGGBB`)، `label` (تا ۴ بایت)، `lcd_message` (تا ۴۰ بایت)، `timing_tolerance_us` (۰ تا ۱۰۰۰۰۰۰ integer)، `keep_outputs_on_cancel` (boolean)، `board_profile_key` و `board_profile_mode` (هر دو با هم). مقادیر غیر boolean/عددی مطابق schema string هستند. حالت پروفایل `ordinary-relays` یا `cinema-seat-motion` است. پروفایل ثبت‌شدهٔ ناسازگار و semantic ID متناقض رد می‌شوند. در نبود پروفایل واقعی، نگاشت ثابت بومی و حدود عددی بررسی می‌شوند.

### Strip stream

در سطح افکت `default_fps` (۱ تا ۱۲۰)، `default_pixels` (۱ تا ۱۰۰) و `duration_ms` (۱۰۰ تا ۳۶۰۰۰۰۰) الزامی‌اند. `program` شامل `primitive`، `primary` و `period_ms` (۵۰ تا ۳۶۰۰۰۰۰) است. رنگ object با `red`/`green`/`blue` عددی ۰ تا ۲۵۵ است.

- `alternating-zones` با `secondary`، `step_ms` (۱۰ تا period) و `swap_after_steps` (۱ تا ۱۰۲۴) و `dim_intensity` (۰ تا ۲۵۵).
- `envelope` با ۲ تا ۲۵۶ نقطهٔ `{ "at_ms": 120, "intensity": 90 }`، زمان صعودی و کمتر از period، شدت ۰ تا ۲۵۵.
- `converging-points` با `tail_pixels` صفر تا ۱۰۰.
- `layers` با `pixels_per_meter` (۱ تا ۱۰۰۰)، `segments` (۱ تا ۶۴ با `id`, `name`, `pixels` یکتای صفرمبنا)، `layers` (۱ تا ۶۴ با `id`, `name`, `segment_id`, `enabled`, `primitive`, `primary`, `secondary`, `period_ms`, `phase_ms`, `duty_percent`, `easing`, `reverse`). لایه‌ها از `solid`, `gradient`, `ramp`, `blink`, `breathe` استفاده می‌کنند. phase از ۰ تا کمتر از period و duty از ۰ تا ۱۰۰ است. همهٔ فیلدهای لایه الزامی هستند.

### پیش‌نمایش، ثبت و جلوگیری از بازنویسی

از مسیر `controller.effects.library.get` کتابخانه و `etag` دریافت می‌شود. سپس `controller.effects.library.set` با JSON زیر فراخوانی می‌شود:

```json
{"library": {"effects": [], "groups": {}}, "if_match": "<etag from get>", "mode": "append-preview"}
```

آرایهٔ خالی مثال بالا placeholder است و باید با تعریف‌های واقعی جایگزین شود. در `append-preview` هیچ ذخیره‌ای انجام نمی‌شود. نتیجه شامل تعریف‌های آمادهٔ ثبت با شناسه و نام نهایی و ETag اولیه است. نام تکراری با پسوندهای ` 2`، ` 3` و ... و ID تکراری sequence از شمارهٔ آزاد، strip با `-2` و ... حل می‌شود. دسته‌های جدید افزوده می‌شوند و دسته‌های موجود و icon آن‌ها حفظ می‌شوند.

پس از تأیید کاربر، همان سند ورودی و همان ETag با `mode: "append"` فرستاده می‌شود. تغییر کتابخانه بین preview و commit باعث خطا و نیاز به پیش‌نمایش مجدد است. ثبت در یک عملیات ذخیرهٔ configuration انجام و مجدداً اعتبارسنجی می‌شود. هیچ مسیر `play`, `run`, `publish_and_run`, یا IPC کنترل خروجی فراخوانی نمی‌شود. هر تعریف با یک ID مستقل وارد کاتالوگ می‌شود. برای گروه‌های تکراری تطابق نام بدون حساسیت به حروف استفاده می‌شود و نام و icon قبلی حفظ می‌شوند.

## استفاده در دو برنامه

در Pealayer، از پنل Effects Library روی کارت افکت سخت‌افزاری انتخاب را با کلیک یا Ctrl+کلیک انجام دهید. از منوی کارت `Copy Effect to Clipboard` و از نوار پنل `Copy Selected Effects` یا `Copy All User Effects` را انتخاب کنید. `Paste Effects from Clipboard` پیش‌نمایش را باز می‌کند. Ctrl+C و Ctrl+V در پنل در زمان ویرایش‌نکردن متن در دسترس هستند.

در PCController، صفحات Programs & effects و Effect library files & folders همین چهار عمل را دارند. در جدول Ctrl+کلیک یا Shift+کلیک چند ردیف را انتخاب می‌کند. Ctrl+C/Ctrl+V در جدول عمل clipboard را فراخوانی می‌کنند. پیش‌نمایش را بررسی کرده و با `Import effects` ثبت کنید یا Cancel را بزنید.

افکت‌های نمونه فقط برای authoring و شبیه‌سازی آفلاین تهیه شده‌اند. حدود عددی و نگاشت native بررسی می‌شود. وضعیت اتصال، پروفایل واقعی و حرکت فیزیکی همچنان در مسیر مجزای اجرای صریح توسط سیستم کنترل می‌شوند.
