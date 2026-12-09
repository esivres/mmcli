# Аутентификация mmcli на Mattermost с SSO-only входом

Исследование: как адаптировать mmcli под сервер, где вход возможен только через SSO
(OpenID Connect/SAML), а вход по паролю (`EmailSettings.EnableSignInWithEmail`,
`EnableSignInWithUsername`, LDAP) отключён.

Дата: 2026-10-13. Источники: исходники `github.com/mattermost/mattermost` (ветка master
на момент исследования), docs.mattermost.com, api.mattermost.com, RFC 6749/8628.

## Краткое резюме и рекомендация

**Рекомендуемый вариант — Personal Access Token (PAT).** Он уже полностью поддержан
текущим кодом mmcli (`mmcli login --token-stdin` создаёт token-контекст, токен хранится
в keyring, REST и WebSocket работают, повторный вход не требуется). Минимальная
адаптация сводится к трём вещам:

1. Документация/UX: объяснить пользователю, как получить PAT под SSO-входом
   (войти в веб-интерфейс через SSO → Profile → Security → Personal Access Tokens),
   и что для не-админов админ должен выдать роль «Allow this account to generate
   personal access tokens» + включить `ServiceSettings.EnableUserAccessTokens`.
2. До логина читать `GET /api/v4/config/client` и при `EnableSignInWithEmail=false`,
   `EnableSignInWithUsername=false` выдавать понятное сообщение вместо обречённого
   password-login и не сохранять бесполезный пароль в keyring.
3. При 401 на token-контексте — сообщение с диагнозом («токен отозван/истёк,
   создайте новый»), а не молчаливый отказ.

Вариант «Mattermost как OAuth 2.0 provider» (PKCE + loopback-redirect) — правильный
долгосрочный «настоящий SSO-логин» для CLI (браузер, код, без хранения долгоживущих
секретов), но требует регистрации OAuth-приложения на сервере и заметного объёма кода.
Вариант «переиспользовать cookie MMAUTHTOKEN» — хрупкий хак, не рекомендуется.
Device authorization flow (RFC 8628) в Mattermost не найден.

---

## 1. Что происходит с `POST /api/v4/users/login` при отключённом password-login

### 1.1. Ошибки

Хендлер `login()` — `server/channels/api4/user.go`
(<https://github.com/mattermost/mattermost/blob/master/server/channels/api4/user.go>,
функция `login`):

- Все ошибки логина маскируются (defer-блок с whitelist «не маскировать»). Если
  включён хотя бы один из SSO-методов (`SamlSettings.Enable`, `GitLabSettings.Enable`,
  `GoogleSettings.Enable`, `Office365Settings.Enable`, `OpenIdSettings.Enable`),
  **любая** ошибка логина заменяется на:
  - id: `api.user.login.invalid_credentials_sso`
  - HTTP: 401
  - текст: «Enter a valid email or username and/or password, or sign in using another
    method.» (`server/i18n/en.json`,
    <https://github.com/mattermost/mattermost/blob/master/server/i18n/en.json>).
- Если SSO не включён, в зависимости от флагов выдаётся
  `api.user.login.invalid_credentials_email_username` / `_email` / `_username` (те же
  401). Источник: тот же defer-блок `login()`.
- Отдельный случай: у пользователя `AuthService != ""` (аккаунт привязан к SSO/SAML)
  — `authenticateUser()` в `server/channels/app/authentication.go` возвращает
  `api.user.login.use_auth_service.app_error` (HTTP 400, текст «Please sign in using
  {{.AuthService}}.»). Но при включённом SSO эта ошибка тоже маскируется в
  `invalid_credentials_sso` (она не входит в whitelist не-маскируемых).
  Источники: `server/channels/app/authentication.go`, функция `authenticateUser`;
  `server/i18n/en.json`.

**Вывод для mmcli:** по ответу `POST /users/login` нельзя отличить «неверный пароль»
от «password-login отключён» — при включённом SSO сервер всегда отвечает 401
`invalid_credentials_sso`. Полагаться на текст/id ошибки бесполезно; клиенту нужен
config-признак (см. 1.2).

### 1.2. Config-признаки, видимые клиенту без аутентификации

`GET /api/v4/config/client` — хендлер `getClientConfig()` в
`server/channels/api4/config.go`
(<https://github.com/mattermost/mattermost/blob/master/server/channels/api4/config.go>):

- **Без сессии** отдаётся `GenerateLimitedClientConfig`
  (`server/config/client.go`,
  <https://github.com/mattermost/mattermost/blob/master/server/config/client.go>,
  функция `GenerateLimitedClientConfig`), в том числе:
  - `EnableSignInWithEmail`, `EnableSignInWithUsername` (всегда),
  - `EnableLdap`, `EnableSaml` (при лицензии),
  - `EnableSignUpWithOpenId`, `EnableSignUpWithGoogle`, `EnableSignUpWithOffice365`,
    `EnableSignUpWithGitLab` (при лицензии),
  - `EnableMultifactorAuthentication`, `EnforceMultifactorAuthentication` (enforce —
    только при лицензии с фичей MFA).
- **С сессией** отдаётся полный `GenerateClientConfig`, добавляющий в том числе
  `EnableUserAccessTokens`, `EnableOAuthServiceProvider`,
  `MaximumPersonalAccessTokenLifetimeDays` (источник: та же `server/config/client.go`).

**Критерий SSO-only для клиента:** `EnableSignInWithEmail=false` и
`EnableSignInWithUsername=false` и `EnableLdap=false`. В этом случае password-login
гарантированно не сработает, и mmcli может сразу предложить token-режим.

---

## 2. Вариант: Personal Access Token (PAT)

### 2.1. Как пользователю создать PAT при SSO-only логине

1. Войти в веб-интерфейс Mattermost через SSO (браузер, обычный SAML/OIDC-логин).
2. **Profile → Security → Personal Access Tokens → Create Token**, ввести описание,
   сохранить, **скопировать токен сразу** — повторно он не показывается.

Источники: docs.mattermost.com,
<https://docs.mattermost.com/developers/integrate/reference/personal-access-token>
(раздел «Create a personal access token», шаги 5–7).

### 2.2. Что нужно от админа сервера

- `ServiceSettings.EnableUserAccessTokens=true` (System Console → Integrations →
  Integration Management; в config.json по умолчанию `false` — источник:
  `server/public/model/config.go`, `SetDefaults`, и docs:
  <https://docs.mattermost.com/administration-guide/configure/integrations-configuration-settings>,
  раздел «Enable personal access tokens»).
- **По умолчанию PAT может создавать только System Admin.** Обычному пользователю
  админ выдаёт это через System Console → User Management → Users → Manage Roles →
  «Allow this account to generate personal access tokens». Источники: та же страница
  docs (шаги 2–4) и исходники: роль `system_user_access_token` с правами
  `create_user_access_token`/`read_user_access_token`/`revoke_user_access_token`
  определена в `server/public/model/role.go` (функция `MakeDefaultRoles`), а в
  дефолтной роли `system_user` этих прав нет; проверка в хендлере
  `createUserAccessToken` — `server/channels/api4/user.go`.

### 2.3. Механика на сервере

- Создание: `POST /api/v4/users/{user_id}/tokens` (тело `{"description": "..."}`,
  опционально `expires_at`, ms) — источник: `server/channels/api4/user.go`,
  `createUserAccessToken`; описание эндпоинта: api.mattermost.com,
  <https://docs.mattermost.com/api/reference/create-user-access-token>.
- Токен — непрозрачная строка (`model.NewId()`), используется как
  `Authorization: Bearer <token>` (docs: «function similar to session tokens and can
  be used by integrations to authenticate against the REST API» — PAT-страница
  docs.mattermost.com).
- При первом использовании PAT превращается в обычную сессию
  (`createSessionForUserAccessToken` — `server/channels/app/session.go`): сессия с
  `Session.Props["type"]="user_access_token"`, `IsOAuth=false`, срок жизни
  `SessionUserAccessTokenExpiryHours = 100*365*24` (100 лет,
  `server/public/model/session.go`), но если у PAT задан `ExpiresAt`, сессия
  обрезается до него.

### 2.4. REST, WebSocket, лимиты, срок жизни

- **REST:** полный доступ от имени пользователя («give full access to the account» —
  docs, integrations-configuration-settings, раздел «Enable personal access tokens»).
- **WebSocket:** работает — авторизация WS проходит тем же парсингом токена
  (`ParseAuthTokenFromRequest` → cookie/`Bearer`/`Token`/query → `GetSession`) в
  `server/channels/web/handlers.go` (метод `ServeHTTP`), а `connectWebSocket`
  использует полученную сессию (`server/channels/api4/websocket.go`). PAT-сессия —
  обычная сессия, поэтому проходит.
- **Срок жизни:** по умолчанию бессрочный (`ExpiresAt=0`). Если админ задал
  `ServiceSettings.MaximumPersonalAccessTokenLifetimeDays > 0`, сервер требует, чтобы
  новый PAT имел `expires_at` в пределах лимита, иначе 400
  (`validateUserAccessTokenExpiry` — `server/channels/app/session.go`; дефолт поля — 0,
  «unlimited»: `server/public/model/config.go`, комментарий к
  `MaximumPersonalAccessTokenLifetimeDays`). Истёкший PAT → 401
  `app.user_access_token.expired` (`server/i18n/en.json`). Есть эндпоинт ротации
  `POST /api/v4/users/tokens/rotate` (`rotateUserAccessToken` —
  `server/channels/api4/user.go`).
- **Лимиты:** сессии пользователя (включая PAT-сессии) ограничены
  `maxSessionsLimit = 500`, при превышении вытесняются least-recently-used
  (`limitNumberOfSessions` — `server/channels/app/session.go`, MM-55320).
- **Отзыв/инвалидация:** пользователь — в UI (Profile → Security) или
  `POST /api/v4/users/tokens/revoke`; админ — enable/disable/revoke/search через
  `/api/v4/users/tokens/*` (маршруты в `server/channels/api4/user.go`). Revoke удаляет
  токен и сессию (`RevokeUserAccessToken` — `server/channels/app/session.go`).
  Деактивация пользователя убивает PAT (`user.DeleteAt != 0` в
  `createSessionForUserAccessToken`).
- **Смена пароля:** `UpdatePassword` при `TerminateSessionsOnPasswordChange=true`
  (по умолчанию включён на новых установках — `server/public/model/config.go`,
  `SetDefaults`) отзывает все сессии пользователя, кроме текущей
  (`server/channels/app/user.go`, функция `UpdatePassword`). PAT-сессии — обычные
  строки в `Sessions`, поэтому тоже отзываются (вывод из кода; для SSO-пользователей
  смена пароля обычно невозможна/неприменима).

### 2.5. Взаимодействие с enforced MFA

Проверено в исходниках, явный запрет PAT при принудительном MFA **не найден**:

- Middleware `MFARequired` (`server/channels/app/authentication.go`) применяется ко
  всем `APISessionRequired`-эндпоинтам (`RequireMfa: true` в
  `server/channels/web/handlers.go`, функция `APISessionRequired`) и требует
  `user.MfaActive`, когда лицензия имеет фичу MFA и включены
  `EnableMultifactorAuthentication` + `EnforceMultifactorAuthentication`.
- Исключения из требования MFA: OAuth-сессии (`session.IsOAuth`), **пользователи с
  `AuthService` не `email`/`ldap`** (т.е. SSO/SAML/OIDC-пользователи), боты, и
  `GET /api/v4/users/me` (источник: `MFARequired`, `server/channels/app/authentication.go`).
- Хендлер создания PAT не содержит отдельной MFA-проверки
  (`createUserAccessToken` — `server/channels/api4/user.go`).

Следствие: на SSO-only сервере с enforced MFA SSO-пользователь (AuthService=saml/
openid) полностью освобождён от MFA-требований, PAT работает. Для email/ldap-
пользователей при enforced MFA PAT-сессии блокируются 403
`api.context.mfa_required.app_error`, пока у пользователя не включён MFA. Правило
вида «при enforced MFA PAT запрещены» в коде отсутствует; в документации PAT-страницы
MFA-ограничений не найдено (проверено: текст страницы
<https://docs.mattermost.com/developers/integrate/reference/personal-access-token> —
упоминаний MFA нет).

### 2.6. Что уже готово в mmcli, что доделать

Уже готово (проверено по коду репозитория):

- `mmcli login --url URL --token-stdin` → `loginWithToken`
  (`internal/cli/handlers.go`): валидирует токен через `GET /api/v4/users/me`,
  кладёт его в keyring (`token:<ctx>`, `internal/secrets/store.go`), сохраняет
  контекст с `Auth: config.AuthToken` (`internal/config/config.go`, константа
  `AuthToken = "token"`), старый пароль из keyring удаляется.
- Клиент: `mm.New(url, token, "", "")` — при пустом `loginID` re-login отключён, 401
  → ошибка «access token rejected (invalid, expired or revoked)»
  (`internal/mm/client.go`, `doWithRetry`, строки с `c.loginID == ""`).
- WebSocket: `DialWS` шлёт `Authorization: Bearer <token>`
  (`internal/mm/ws.go`) — PAT работает для `mmcli stream` (stream перед коннектом
  делает REST-вызов `Me()` для «прогрева» токена — `internal/cli/stream.go`).

Доделать (минимум):

1. В `cmdLogin`/документации — инструкция получения PAT под SSO и формулировка, что
   `login --token-stdin` — штатный путь для SSO-only серверов.
2. Детект SSO-only до логина через `GET /api/v4/config/client` (см. 1.2): не пытаться
   в `POST /users/login`, не сохранять пароль, сразу предлагать `--token-stdin`.
3. При 401 token-контекста — сообщение с диагнозом (токен отозван/истёк; обновите
   через `mmcli login --token-stdin`) и, возможно, детект 501
   `app.user_access_token.disabled` («PAT отключены на сервере», текст из
   `server/i18n/en.json`).

---

## 3. Вариант: Mattermost как OAuth 2.0 provider

Документация: <https://docs.mattermost.com/developers/integrate/apps/authentication/oauth2>
(«Use OAuth2.0 with Mattermost»); маршруты в исходниках:
`server/channels/web/oauth.go` (`InitOAuth`).

- **Статус.** В текущей документации пометки experimental нет — описан как обычная
  функция «OAuth 2.0 service provider» (включение: System Console → Integrations →
  Integration Management → Enable OAuth 2.0 Service Provider, по умолчанию off;
  <https://docs.mattermost.com/administration-guide/configure/integrations-configuration-settings>).
  Ранее в документации встречался как экспериментальный — **не подтверждено
  первоисточником** (проверено: актуальная страница docs, поиск по docs.mattermost.com).
- **Регистрация приложения.** Вручную: Product menu → Integrations → OAuth 2.0
  Applications → Add (нужно право `manage_oauth`; по умолчанию — админы, зависит от
  настройки «Restrict managing integrations to Admins»). Программно: Dynamic Client
  Registration, `POST /api/v4/oauth/apps/register` (RFC 7591), только при
  `EnableDynamicClientRegistration=true` (по умолчанию false; endpoint публичный,
  без аутентификации — в docs приведено security-предупреждение). Источники:
  <https://docs.mattermost.com/developers/integrate/apps/authentication/oauth2>
  (разделы «Register your application», «Dynamic Client Registration»),
  <https://docs.mattermost.com/administration-guide/configure/integrations-configuration-settings>
  (раздел «Enable dynamic client registration»),
  `server/channels/api4/oauth.go` (маршрут `/api/v4/oauth/apps/register`).
- **Flows.** Authorization code (confidential и public клиенты) и implicit
  (не рекомендован). **PKCE (RFC 7636, только S256) обязателен для public-клиентов**
  и опционален для confidential. Public-клиенты не получают refresh token;
  confidential — получают. Источник: разделы «Understanding client types»,
  «Supported OAuth flows», «PKCE», «Refresh tokens» той же страницы docs.
- **Эндпоинты** (docs, раздел «OAuth endpoints»; маршруты в `server/channels/web/oauth.go`):
  Authorize `GET/POST /oauth/authorize`, Token `POST /oauth/access_token`,
  UserInfo `GET /api/v4/users/me`, discovery `GET /.well-known/oauth-authorization-server`
  (RFC 8414). Управление приложениями: `/api/v4/oauth/apps/*`
  (`server/channels/api4/oauth.go`).
- **CLI UX.** Подходит authorization code flow с loopback-redirect: CLI поднимает
  `http://127.0.0.1:<port>/callback`, открывает браузер на
  `/oauth/authorize?...&redirect_uri=http://127.0.0.1:<port>/callback&response_type=code&code_challenge=...`,
  пользователь логинится через SSO и подтверждает доступ, CLI меняет code на token.
  Callback URLs по docs должны начинаться с `http://`/`https://` — loopback допустим;
  out-of-band (`urn:ietf:wg:oauth:2.0:oob`) **не найден** (проверено: страница docs,
  `server/channels/web/oauth.go` — отдельного OOB-механизма нет).
- **Срок жизни токена.** OAuth-сессия живёт `SessionLengthSSOInHours`
  (= `SessionLengthSSOInDays`, по умолчанию 30 суток — `server/public/model/config.go`,
  `SetDefaults`; установка срока — `GetOAuthAccessTokenForCodeFlow` в
  `server/channels/app/oauth.go`). Confidential-клиенты обновляют его через refresh
  token.
- **Что нужно от админа:** включить provider + зарегистрировать приложение mmcli
  (client_id/secret, callback `http://127.0.0.1:*`) или включить DCR. Пользователь
  при первом логине видит экран согласия (если приложение не «trusted»; trusted
  может назначить только админ).

Ограничения/риски: объём кода (HTTP-сервер на loopback, state/PKCE, refresh);
приложение привязано к конкретному серверу (регистрация на каждом); токены короткоживущие
(30 дней), нужен refresh flow; при удалении приложения доступ отзывается у всех.

## 4. Вариант: переиспользование браузерной сессии (cookie `MMAUTHTOKEN`)

- `MMAUTHTOKEN` — это **session token** (константа `model.SessionCookieToken =
  "MMAUTHTOKEN"`, `server/public/model/session.go`), компаньон `MMUSERID`.
  Ставится при логине: HttpOnly, Secure при https, SameSite=None в embedded-сценарии
  (создание `http.Cookie{Name: model.SessionCookieToken, HttpOnly: true, Secure: <при
  https>}` в `server/channels/api4/user.go`; общий helper — `App.AttachSessionCookies`,
  вызывается из хендлеров логина/логаута `server/channels/api4/user.go` и
  `server/channels/web/context.go`).
- Работает для REST (cookie) и для WebSocket (middleware разбирает токен из cookie —
  `ParseAuthTokenFromRequest`, `server/channels/app/authentication.go`).
- Срок жизни: `ServiceSettings.SessionLengthWebInDays` (по умолчанию 30 дней;
  для новых установок — 180; при включённом `ExtendSessionLengthWithActivity`
  продлевается активностью) — `server/public/model/config.go`, `SetDefaults`.
- Как экспортировать: DevTools → Application/Storage → Cookies → скопировать значение
  `MMAUTHTOKEN` (HttpOnly не мешает — cookie видна в DevTools; из JS недоступна),
  либо поймать свой же логин через `curl -c`.
- Риски (честная оценка): (1) сессия общая с веб-логином — «Logout» / «Invalidate
  all sessions» в любой точке (админ при инциденте, смена пароля при
  `TerminateSessionsOnPasswordChange`) молча ломает CLI; (2) ротация непредсказуема
  (`ExtendSessionLengthWithActivity`); (3) использование не предусмотрено API для
  сторонних клиентов — поведение может меняться между релизами; (4) секрет
  пользовательского браузера по ценности равен полному аккаунту. Как временный
  дебаг-инструмент сойдёт, как штатная схема — нет.

## 5. Device Authorization Flow (RFC 8628)

**Не найдено.** Проверено:

- маршруты OAuth в исходниках (`server/channels/web/oauth.go` — весь набор
  `/oauth/*`; `server/channels/api4/oauth.go` — `/api/v4/oauth/apps/*`) — эндпоинтов
  device authorization (`/oauth/device_authorization`, `device_code`,
  `authorization_pending` и т.п.) нет;
- документация OAuth-эндпоинтов
  (<https://docs.mattermost.com/developers/integrate/apps/authentication/oauth2>,
  раздел «OAuth endpoints») — перечислены только authorize/token/userinfo;
- поиск по docs.mattermost.com и web-поиск фиче-реквестов — признаков реализации или
  анонсов нет.

Итог: идеального CLI-UX «введите код на странице» у Mattermost сегодня нет; ближайший
эквивалент — OAuth authorization code с loopback (п. 3).

## 6. Сравнительная таблица

| Критерий | PAT (п. 2) | OAuth provider (п. 3) | Cookie MMAUTHTOKEN (п. 4) |
|---|---|---|---|
| Что нужно от админа | `EnableUserAccessTokens=true` + роль создателю токена | Включить provider + зарегистрировать приложение (или DCR) | Ничего |
| UX пользователя | Один раз: SSO-логин в браузере → создать токен → вставить в CLI | Каждый логин: браузер → SSO → согласие → redirect | Копирование cookie из DevTools |
| Срок жизни | Бессрочно (или лимит `MaximumPersonalAccessTokenLifetimeDays`) | Access 30 дней (SessionLengthSSO) + refresh (confidential) | Веб-сессия: 30/180 дней, продление активностью |
| WebSocket (`mmcli stream`) | Да | Да (токен = сессия) | Да |
| Объём кода в mmcli | **Ноль** (уже работает) | Существенный (loopback-сервер, PKCE, state, refresh) | Минимальный, но хрупкий |
| Риски | Токен = полный аккаунт, хранить в keyring; админ может массово отозвать | Приложение видят все пользователи сервера; consent-экран | Ломается при logout/инвалидации сессий; недокументировано |
| MFA (enforced) | SSO-пользователи освобождены; email/ldap — нужен enrolled MFA | Не применяется (OAuth-сессии exempt) | Как у веб-сессии |

## 7. Рекомендация для mmcli

**Минимальная адаптация — PAT-путь, уже реализованный (`login --token-stdin`):**

1. Документация: SSO-only = штатный сценарий для token-контекста; инструкция
   получения PAT (п. 2.1) и требования к админу (п. 2.2).
2. В `login` до password-логина: `GET /api/v4/config/client`; если
   `EnableSignInWithEmail=false`, `EnableSignInWithUsername=false`, `EnableLdap` не
   «true» — не пытаться логиниться по паролю, вывести подсказку про `--token-stdin`.
3. Password-контексты на SSO-only сервере при истёкшем токене: re-login упирается в
   401 `invalid_credentials_sso` — пробрасывать сообщение «password login отключён,
   пересоздайте контекст через --token-stdin» вместо ретраев (сейчас клиент сделает
   один re-login и упадёт с общей ошибкой — см. `internal/mm/client.go`).
4. Token-контекст: при 401 — диагностика (отозван/истёк; 501
   `app.user_access_token.disabled` = «PAT запрещены админом»).

**Среднесрочно (отдельной задачей):** команда `mmcli login --sso` — OAuth
authorization code с PKCE и loopback-redirect (п. 3): настоящий SSO-логин без
долгоживущих секретов, но требует регистрации приложения на сервере и DCR/админских
действий, поэтому как единственный путь рискованно.

Cookie-вариант не реализовывать.

## Открытые вопросы

1. Точное поведение `UpdatePassword` + `TerminateSessionsOnPasswordChange` в отношении
   PAT-сессий подтверждено только чтением кода (PAT-сессии — строки `Sessions`);
   не проверялось живым сервером.
2. Стоимость consent-экрана OAuth для «trusted» приложений и поведение DCR-allowlist
   (`DCRRedirectURIAllowlist`) на конкретных версиях сервера — стоит проверить на
   целевом сервере перед реализацией `--sso`.
3. Исторический статус «experimental» у OAuth provider — не подтверждён
   первоисточником (в актуальных доках пометки нет).
4. Минимальная версия сервера с нужными фичами: PAT — с 4.1 (api.mattermost.com,
   <https://docs.mattermost.com/api/reference/create-user-access-token>,
   «Minimum server version: 4.1»); PKCE/DCR — заметно свежее, точную границу не
   искали (проверено: не искалось; по коду — в ветке master).
