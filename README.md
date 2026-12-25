# mmcli

Простой консольный клиент Mattermost. Stateless: каждый запуск — отдельный
процесс, который ходит к серверу по REST. Секреты (пароль, кешированный
session-токен) хранятся в системном keyring (Secret Service на Linux, Keychain на macOS).

## Установка

```sh
brew tap esivres/tap
brew trust esivres/tap   # Homebrew 7+: third-party taps must be trusted once
brew install --cask esivres/tap/mmcli
```

На Linux имя `mmcli` занято ModemManager (`/usr/bin/mmcli`): в скриптах
вызывайте `$(brew --prefix)/bin/mmcli`.

## Сборка

```sh
go build -o mmcli ./cmd/mmcli
```

Релиз: пуш тега `v*` — GoReleaser собирает бинарники и обновляет
cask в `esivres/homebrew-tap` (нужен секрет `TAP_GITHUB_TOKEN`).

## Аутентификация

Логин по login_id + паролю; полученный session-токен кешируется в keyring и
переиспользуется между запусками. При истечении токена (401) клиент
автоматически перелогинивается один раз.

```sh
# пароль из stdin (предпочтительно)
printf '%s' "$PASSWORD" | mmcli login \
  --context work \
  --url https://mm.example.com \
  --login-id me@example.com \
  --team myteam \
  --password-stdin
```

Источник пароля при login (по приоритету): `--password` → `--password-stdin`
→ `$MMCLI_PASSWORD` → строка из stdin.

### Вход через SSO (login --sso)

Для серверов, где парольный вход отключён (только SSO): OAuth 2.0
authorization code flow с PKCE и loopback-redirect против встроенного
OAuth-провайдера Mattermost. mmcli поднимает `http://127.0.0.1:<port>/callback`,
открывает браузер, пользователь логинится (SSO) и подтверждает доступ;
токены сохраняются в keyring.

```sh
mmcli login --sso --context work --url https://mm.example.com --team myteam
```

Требования к серверу: включён «Enable OAuth 2.0 Service Provider» (System
Console → Integrations → Integration Management). Регистрация приложения:
либо dynamic client registration (по умолчанию; на сервере должен быть
включён «Enable dynamic client registration»), либо приложение, зарегистрированное
админом (Integrations → OAuth 2.0 Applications) с callback
`http://127.0.0.1:<port>/callback`: тогда передаётся `--client-id`. Ручное
приложение может быть public (без секрета: только PKCE, refresh token не
выдаётся) или confidential — тогда нужен его client secret. Секрет в argv
виден в `ps` и истории shell, поэтому предпочтительны `--client-secret-stdin`
(первая строка stdin) или `$MMCLI_CLIENT_SECRET`; приоритет — флаг, stdin,
переменная окружения.

Детали:

- Регистрация привязана к порту redirect URI (сервер сравнивает точное
  совпадение). mmcli переиспользует сохранённый порт, повторные логины обычно
  не требуют нового согласия. `--port N` принудительно задаёт порт
  (например, если регистрация ручная и порт занят).
- DCR и confidential-приложения (ручная регистрация с секретом) получают
  refresh token; истёкший access token обновляется прозрачно при первом 401
  (с ротацией refresh token). Отозванный refresh token — окончательная
  ошибка, а не повод переподключаться. Public-клиент без секрета refresh
  token не получает: после истечения access token нужен повторный `login --sso`.
- `--no-browser` не открывает браузер, а только печатает URL (удобно по SSH).
  Loopback-callback должен доходить до машины пользователя, а не до сервера,
  поэтому пробросьте порт: `ssh -L 8315:127.0.0.1:8315 user@host`, затем
  `--no-browser --port 8315` (тот же порт, что в регистрации).
  `--timeout` задаёт время ожидания (по умолчанию 5 минут).
- Контекст с `auth: "oauth"`; client_id хранится в config.json, секрет и
  токены — в keyring. `mmcli logout` очищает токены (access и refresh) и
  пароль, но оставляет регистрацию приложения (client_id, порт, секрет),
  чтобы следующий `login --sso` переиспользовал её без нового согласия.

### Вход через SSO без OAuth-приложения (login --sso --desktop)

Если включить OAuth provider или добавить callback URL нельзя, mmcli
использует тот же SSO-обмен, что и desktop-клиент Mattermost. OAuth-приложение,
`client_id` и callback не нужны: достаточно работающего SSO на сервере.

```sh
mmcli login --sso --desktop --context work --url https://mm.example.com
```

mmcli печатает URL входа и открывает браузер. После SSO браузер попадает на
`https://<host>/login/desktop?...&server_token=...`; скопируйте URL из адресной
строки и вставьте его в терминал. mmcli обменяет одноразовый `server_token` на
обычную сессию (`MMAUTHTOKEN`) и сохранит её в keyring. Метод SSO (`openid`,
`saml`, `gitlab`, `google`, `office365`) определяется по
`GET /api/v4/config/client`; если методов несколько, укажите `--sso-service`.

Детали:

- `server_token` одноразовый и короткоживущий; вставляйте URL сразу. Не нажимайте
  «Open Mattermost»: токен в URL предназначен для CLI.
- Страница может попытаться открыть `mattermost-dev://`; если браузер её
  заблокировал, URL остаётся в адресной строке. Если браузер ушёл на ошибку,
  вернитесь назад и скопируйте URL.
- Токен в URL — секрет: не пересылайте его и очистите историю, если это важно.
- Контекст получает `auth: "session"`: refresh token нет, сессия живёт как
  обычная браузерная. По истечении повторите `login --sso --desktop`.
- `--no-browser` только печатает URL (удобно по SSH); открыть его всё равно надо
  на машине с браузером, а callback вставить в терминал.

### Bot account

Бот не может войти по паролю — только по personal access token. Токен
проверяется при login (`/users/me`), хранится в keyring; перелогина нет,
отозванный или истёкший токен — ошибка.

```sh
printf '%s' "$BOT_TOKEN" | mmcli login \
  --context bot \
  --url https://mm.example.com \
  --team myteam \
  --token-stdin
```

## Контексты

Несколько серверов хранятся как именованные контексты в
`$XDG_CONFIG_HOME/mmcli/config.json` (только не-секретные поля).
`login` делает контекст текущим, только если текущего ещё нет или передан
`--use`: добавление второго контекста (например, бота) не перенаправляет
команды без `--context`.

```sh
mmcli context list
mmcli context current
mmcli context use work
mmcli logout --context work   # стирает токены сессии и пароль, OAuth-регистрацию оставляет
```

## Чтение

```sh
mmcli get <permalink|post_id>            # один пост
mmcli get <permalink|post_id> --thread   # весь тред
mmcli thread <permalink|post_id>         # то же, что get --thread
```

Принимаются permalink (`https://host/<team>/pl/<id>`) и голые 26-символьные ID.

## Поиск

Флаги собираются в search-модификаторы Mattermost (`in:`, `from:`, `after:`,
`before:`), к ним добавляется свободный запрос.

```sh
mmcli search "релиз" --channel ops --from alice \
  --after 2026-01-01 --before 2026-02-01 --limit 50
```

Сервер отдаёт не больше 100 результатов на запрос, поэтому search повторяет
запрос всё дальше в прошлое (`before:` по дате самого старого результата).
Если выдачу обрезал `--limit` (по умолчанию 50) или за один день больше 100
результатов, в stderr выводится предупреждение; `--all` снимает лимит.
Даты `--after`/`--before` — дни по UTC.

Команда автоматически читается на уровне той team, что задана `--team` или
дефолтной для контекста.

## Ответ и публикация

```sh
mmcli reply <permalink|post_id> "текст ответа"   # тред: отвечает в корень нити
mmcli post  <channel|~channel|channel_link> "текст"  # новое сообщение в канал
mmcli post  @username "текст"                   # личное сообщение (team не нужна)
mmcli post  @username "сводка" --file digest.md  # с вложением (--file до 10 раз)
```

## Реакции

```sh
mmcli reactions list   <permalink|post_id>             # реакции на посте
mmcli reactions add    <permalink|post_id> <emoji>...  # добавить (имя без двоеточий)
mmcli reactions remove <permalink|post_id> <emoji>...  # убрать
```

`list` выводит массив реакций по времени добавления: `{"user","post_id",
"emoji","time"}` (username вместо `user_id`, RFC3339 вместо `create_at`).
`add` печатает массив добавленных реакций, `remove` — `{"status":"ok",
"post_id","removed"}`. Повторное добавление и удаление отсутствующей реакции —
ошибка с понятным однострочным сообщением; если в списке несколько emoji и
один не применился, в ошибке перечислены уже применённые. Имена emoji,
начинающиеся с `-` (например `-1`), передавайте после `--`:
`mmcli reactions add <permalink|post_id> -- -1`.

## Вложения

```sh
mmcli file search "инцидент" --ext pdf --after 2026-09-01   # поиск файлов (имя и содержимое)
mmcli file get  <file_id>            # скачать; путь в выводе
mmcli file text <file_id>            # скачать и извлечь текст
```

У постов вложения перечислены в поле `files`. Поиск по содержимому работает,
если сервер извлекает текст файлов (ExtractContent). `file get` сохраняет в
`~/.cache/mmcli/files/<id>/` или в `--out` (существующий файл не
перезаписывается). `file text` понимает текст и логи, docx, xlsx, pdf (нужен
`pdftotext` из poppler), zip (с лимитами на размер, число файлов и
вложенность; пропущенное перечисляется). Длинный текст обрезается посередине
с пометкой (`--max-bytes`). Картинки не распознаются (OCR нет): их нужно
смотреть самим через `file get`.

Отправка: `post`/`reply` с `--file PATH` (до 10 раз; флаги — до `--`).
Файлы проверяются до загрузки. Если загрузка оборвалась на середине, уже
загруженные файлы остаются на сервере без поста, пост не создаётся.

## Каналы и треды

```sh
mmcli channels --since 2026-09-20 --unread   # каналы и личка с новыми сообщениями
mmcli threads  --since 2026-09-20T09:00:00Z  # треды, на которые подписан
```

`channels` выводит все каналы пользователя, включая личку и группы. Первыми идут
каналы с самым свежим сообщением. Поля: `last_post_at`, `unread` (включая ответы
в тредах) и `mentions`. `threads` выводит подписанные треды (нужны свёрнутые
треды на сервере). Первыми идут треды с самым свежим ответом. Каждый тред — это
корневой пост и поля `reply_count`, `last_reply_at`, `unread_replies`,
`unread_mentions`, `participants`. Обе команды обходят все team, если не задан
`--team`. Время указывается как `YYYY-MM-DD` (UTC) или в формате RFC3339.
По умолчанию `threads` выводит не больше 50 тредов (`--limit N` или `--all`).

## Поток событий

```sh
mmcli stream --context work --context bot --mention --dm
```

Держит WebSocket на каждый контекст и печатает по строке JSON на событие
(`posted`, `post_edited`, `post_deleted`) до Ctrl+C. Одно событие, увиденное
несколькими контекстами одного сервера, склеивается в одну строку через
`--merge-window` (1.5 с): `contexts` — кто его видит и может ответить,
`mentions` — чей пользователь упомянут. Фильтры `--mention`, `--dm`,
`--channel` (URL-имя канала, не `@user`) объединяются по ИЛИ; без фильтров —
все посты. Правки и удаления проходят вслед за своим постом, если его вывел
этот же запуск за последние сутки. Строки выходят
в порядке поступления. Служебные строки: `connected`, `disconnected`, `gap` —
события потеряны (сервер не смог возобновить соединение или пропустил
номера). Обрыв определяется и по отсутствию ответа на ping; после успешного
возобновления без пропущенных событий `connected` выходит через ~2 с.
При сильной задержке сети `gap` может прийти
уже после `connected`. Отклонённый самим Mattermost токен, логин или OAuth
refresh — окончательный отказ: если отклонена первая же попытка, `stream` сразу
завершается с ошибкой; иначе печатает `failed` и завершается с ненулевым
кодом, когда не осталось живых контекстов.

## Вывод

По умолчанию — компактный JSON (потребитель — автоматизация). `--pretty` —
форматированный JSON. Посты разворачиваются в плоский вид с ISO-временем,
username и каналом (`channel`: имя канала, `@user` для лички, название для
группового чата; нет поля — канал не удалось определить) вместо сырых ID;
тред/поиск отдаются в хронологическом порядке (старые сверху).

## Замечание про архитектуру

Это намеренно CLI без демона: все команды, кроме `stream`, — request/response.
`stream` держит соединение только пока запущен и не хранит состояние между
запусками.
