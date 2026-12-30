# Creator Deals

A marketplace where brands find content creators by **where their audience really is**, and creators can pitch brands they fit.

One Go program, one Postgres database, one dependency (`lib/pq`). No separate frontend to build.

## What it does

- **Creators** connect Instagram or YouTube, or show their Insights on a call. They see briefs they fit, pitch brands and get a shareable media kit.
- **Brands** are checked by an admin first. They post briefs, get requests with the best match on top, search creators and send invites.
- **Deals** go from draft to approval, live, paid and reviewed. Chat opens once a request is accepted.
- **Admins** verify brands, run verification calls, answer problem reports and freeze bad accounts.

## Run it on your computer

You need Go 1.25 or newer and a Postgres database (a free Supabase project works).

```sh
cp .env.example .env      # fill in DATABASE_URL, TOKEN_KEY and ADMIN_EMAILS
go run . seed             # optional: made-up accounts to click around with
go run .                  # http://localhost:8080
```

The database tables are created on the first run. Log in with any email; with `DEV_LOGIN=true` the code prints in the terminal. After seeding, try `brand@demo.test` and `creator1@demo.test`.

## Where audience numbers come from

| | Route 1: login | Route 2: call |
|---|---|---|
| How | Creator connects the account | Creator shares their screen, admin types the numbers |
| Updated | About once a day | When they do another call |
| Counts for | 14 days after the last good update | 60 days |
| Label | Verified by login | Checked on a call |

Login numbers win when both exist. If a login gives no cities, the cities from a call are used.

"Typical views" is the **middle** value of up to 12 recent posts that are at least two days old, so one viral post does not distort it.

### Turn on Instagram

1. Create an app at [developers.facebook.com](https://developers.facebook.com) and add Instagram, using **API setup with Instagram login**.
2. Copy the **Instagram** app ID and secret into `.env`. They differ from the Facebook ones.
3. In the business login settings, add these addresses:
   - Redirect: `BASE_URL/connect/instagram/done`
   - Deauthorize: `BASE_URL/meta/deauthorize`
   - Data deletion: `BASE_URL/meta/delete`
4. Until Meta approves the app, only accounts you add to it can connect.
5. For App Review, ask for `instagram_business_basic` and `instagram_business_manage_insights`, and link `BASE_URL/privacy`.

Creators need a business or creator account. Instagram shares audience data only from 100 followers or 100 engagements.

### Turn on YouTube

1. In [Google Cloud](https://console.cloud.google.com), enable **YouTube Data API v3** and **YouTube Analytics API**.
2. Create an OAuth client of type "Web application" with the redirect `BASE_URL/connect/youtube/done`.
3. Add the scopes `youtube.readonly` and `yt-analytics.readonly`.
4. In testing mode Google allows 100 listed users, and their login ends after 7 days. Request verification to lift both limits.

## How matching works

The rules are in [`internal/match/match.go`](internal/match/match.go).

| Factor | Points |
|---|---|
| Audience area, gender and age | 35 |
| Typical views | 25 |
| Topic and language | 20 |
| Engagement | 10 |
| Reliability on past deals | 10 |

- **60 or more:** the creator can send a request.
- **40 to 59:** they see the brief and what is missing.
- **Below 40:** left out of their feed, still found in search.
- **Musts:** missing half of any must blocks a request, whatever the score.
- **Limits:** 10 pitches in 7 days. Unanswered requests expire after 7 days.

The weights and cut-offs are starting guesses. Change them once you have real deals to learn from. Areas such as Delhi NCR are lists of cities in [`regions.go`](internal/match/regions.go).

## Put it online

Any host that runs a Docker image works.

1. Set `BASE_URL` to your https address and `TRUST_PROXY=true` if the host puts a proxy in front.
2. Remove `DEV_LOGIN`. Set `SUPABASE_URL` and `SUPABASE_KEY`.
3. In Supabase, open Authentication > Email templates and put `{{ .Token }}` in both the **Magic Link** and **Confirm signup** templates. Without it, people get a link and no code. Supabase's built-in email is only for testing, so add your own SMTP before launch.
4. Read the [privacy page](internal/app/templates/privacy.html) and have it checked for your business.

The app refuses to start with `DEV_LOGIN` on a public address.

## Tests

```sh
TEST_DATABASE_URL='postgres://postgres@localhost:5432/postgres?sslmode=disable' go test ./...
```

Each test makes its own database and removes it. Without the variable, database tests are skipped. Instagram and Google are replaced by fake servers, so **the live APIs have not been tried yet**.

## Safety

- Platform logins are encrypted with AES-256-GCM and never sent to the browser.
- Tables live in a private `app` schema that Supabase's public API does not serve.
- Forms from other websites are rejected, and login codes have attempt limits.
- Disconnecting an account deletes its login and numbers at once.

## Not built yet

- Payments. Brands pay creators directly and both sides confirm it.
- Email or WhatsApp alerts for new requests and messages.
- Automatic GSTIN lookup. The app checks for typing mistakes and an admin does the rest.
- Editing a brief after posting it. Close it and post a new one.
- Contracts, saved searches, price suggestions and fake-follower checks.

## Layout

```
main.go              commands: serve, migrate, seed
internal/match       scoring rules and areas
internal/social      Instagram and YouTube
internal/crypt       token encryption
internal/app         pages, database, daily sync
```

The Anek Latin font is by Ek Type, under the [SIL Open Font License](internal/app/static/anek-license.txt).
