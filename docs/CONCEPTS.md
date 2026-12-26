# Concepts

Every term used in this project, in plain words with an everyday analogy. Useful for learning — and for viva questions.

## AI and LLMs

**LLM (Large Language Model)** — A program that reads text and writes text (ChatGPT, Llama…).
*Analogy:* a very well-read friend who answers any question, but charges per word.

**Token** — The unit LLMs count and bill in. Roughly ¾ of an English word; "Kubernetes" may be 2–3 tokens.
*Analogy:* the meter in an auto-rickshaw — you pay per unit, not per trip.

**Input tokens / output tokens** — Tokens in your question (prompt) vs. tokens in the answer (completion). Providers return both in a `usage` object; output tokens are usually more expensive.

**AI agent** — A program that calls an LLM *in a loop*: think → use a tool → think again. Many calls per task, so costs add up quickly.
*Analogy:* an intern who keeps phoning the expert for every small step.

**OpenAI-compatible API** — The request/response format first used by OpenAI (`POST /v1/chat/completions`). Many others copy it (Ollama, vLLM, Groq…), so one proxy works with all of them.

**Streaming (SSE)** — The answer arrives word by word instead of all at once, using *Server-Sent Events* (`Content-Type: text/event-stream`).
*Analogy:* live cricket commentary vs. reading the match report afterwards.

## Networking

**Proxy / reverse proxy** — A server that receives requests on behalf of another server and forwards them. A *reverse* proxy sits in front of the real server; the client doesn't know it's there.
*Analogy:* the canteen counter between you and the kitchen.

**HTTP status codes** — Three-digit result codes. `200` OK · `429` Too Many Requests (we'll use this to say "over budget") · `502` Bad Gateway (the proxy couldn't reach the server behind it).

**Headers** — Labels on a request or response (`Content-Type`, `Authorization`).
*Analogy:* what's written on the outside of an envelope.

**gzip / Content-Encoding** — Compression for HTTP bodies. The proxy must unzip before it can read tokens.
*Analogy:* a vacuum-packed parcel — smaller to send, must be opened to read.

**TCP connection / port** — TCP is the reliable "phone line" between two programs; a port (like `8080`) is the extension number that picks which program answers.

## Identity and security

**Authentication vs. authorization** — *Authentication* answers "who are you?" (we check the virtual key → `401` if unknown). *Authorization* answers "may you do this?" (we check the budget → `429` if used up).
*Analogy:* at the cinema, the ticket checker first checks it's *your* ticket (authentication), then that it's for *this* show (authorization).

**Virtual key** — A key our proxy gives to each agent, looking like a normal API key (`ab-…`). It only works against our proxy, and it tells the proxy exactly which agent is calling. The real provider key stays inside the proxy.
*Analogy:* every hostel student has their own ID card; only the warden holds the master key. A lost ID card is cancelled alone — the locks don't need changing.

**Bearer token** — The format `Authorization: Bearer <token>`: "whoever *bears* (carries) this token may enter". That is why a leaked token is dangerous, and why we never log it.

**Hash (SHA-256)** — A function that turns any text into a fixed-length fingerprint (64 hex characters). Same input → same fingerprint; but you cannot get the input back from the fingerprint.
*Analogy:* a fingerprint identifies a person, but you can't rebuild the person from it.

**Why store only the hash?** — The agents file can then be committed to Git or put in a Kubernetes ConfigMap without leaking keys. To check a key, the proxy hashes it and compares fingerprints.

**Why SHA-256 and not bcrypt?** — Human passwords are short and guessable ("password123"), so they need a deliberately *slow* hash like bcrypt to make guessing expensive. Our keys are 128+ random bits from `crypto/rand` — there is nothing to guess, so a fast hash is enough.

**Owner** — Every agent must name a person or team responsible for it. When an agent overspends at 3 a.m., somebody must be reachable. The proxy refuses to start if an owner is missing.

## Go

**Goroutine** — A lightweight thread managed by Go. Costs a few KB; you can run thousands.
*Analogy:* waiters in a restaurant — one per table, and hiring one is cheap.

**`context.Context`** — A value passed along with a request that carries deadlines, cancel signals and small values (like our start time).
*Analogy:* the order slip clipped to the plate — it travels with the order, and the kitchen can see "cancelled".

**`io.Reader` / stream** — Data you read piece by piece; once read, it's gone.
*Analogy:* water through a pipe — that's why we collect the body in a bucket (`[]byte`) and pour it again.

**Wrapping a reader (decorator)** — A type that holds another `io.Reader` and adds behaviour while passing the data along. Our `usageStreamReader` wraps the provider's stream and *peeks* at every line without slowing it down.
*Analogy:* a ticket checker standing at the train door — passengers keep flowing; he just glances at each ticket.

**Flush** — Push data that is waiting in a buffer out to the network *now*. For streams, every piece must be flushed or the agent sees nothing until the end.

**Parser differential** — Two programs read the same input differently (e.g. `{"stream":false,"stream":true}`: one takes the first key, one the last). An attacker can use the gap. We avoid it by re-encoding the request, so the provider receives exactly what we checked.
*Analogy:* a cheque where the amount in words and in digits differ — the bank and you may read different amounts.

**`sync.Once`** — Runs a function at most one time, even if called from many places. Used so a stream is charged exactly once.

**Mutation testing** — Breaking the code on purpose to check that a test notices. A test that still passes on broken code is not testing anything.

**`httptest.Server`** — A real HTTP server started inside a test, on a random port. Lets us test with a *fake* LLM.
*Analogy:* a mock exam before the real one.

**Race detector (`-race`)** — A Go tool that catches two goroutines touching the same memory at the same time without coordination.
*Analogy:* two people writing on the same register page at once — the race detector is the teacher who notices.

**Table-driven test** — One test function with a list (table) of input → expected output cases. Adding a case = adding one row.

**Structured logging (`slog`)** — Logs as key=value pairs instead of free text, so machines can search them (`input_tokens=11`).

**Fail closed vs. fail open** — When the system is unsure, *fail closed* says "no", *fail open* says "yes". We fail closed: an unknown key gets `401`, and an agent the meter does not know is refused.
*Analogy:* a door with an electronic lock — in a power cut, a bank vault stays locked (closed); a fire exit opens (open).

**401 vs. 403 vs. 429** — `401 Unauthorized`: "I don't know who you are" (no key or a wrong key). `403 Forbidden`: "I know you, but you may not do this". `429 Too Many Requests`: "you may, but you've used up your share".

**Graceful shutdown** — On Ctrl+C, stop taking new work but finish current work before exiting.
*Analogy:* the shop pulls down the shutter halfway — no new customers, but those inside finish shopping.

**Data race** — Two goroutines touch the same memory at the same time, and at least one of them writes. The result depends on luck.
*Analogy:* two people updating the same bank passbook at two counters — one deposit disappears.

**Lost update** — The most common data-race symptom: two "read → add → write" steps interleave, and one addition is overwritten. See the table in [Architecture](ARCHITECTURE.md#the-meter-and-the-mutex).

**Mutex (`sync.Mutex`)** — A lock: `Lock()` waits until no one else holds it, `Unlock()` lets the next one in. Code between them runs one goroutine at a time.
*Analogy:* the single key to the hostel washroom — whoever has the key goes in; everyone else waits.

**`defer`** — Runs a line when the function returns, however it returns. `defer m.mu.Unlock()` makes sure we never forget to unlock.
*Analogy:* "switch off the lights when you leave" — written on the door, so it happens on every exit.

**Check-then-act** — Checking a condition and acting on it as two separate steps; the world can change in between. Until IDEA-2 our budget check was check-then-act, which made the limit *soft*: parallel requests could all pass before any was counted. The fix is to check and reserve in **one** step, under one lock.
*Analogy:* you check the cinema app — 1 seat left — but by the time you pay, someone else booked it. Fixed by holding the seat for you while you pay.

**Reservation (reserve → settle)** — Before a call, hold its worst case (prompt + longest answer) so no one else can spend it; after the call, replace the hold with the real number and free the rest. If the real number never arrives, the whole hold is charged (*fail closed*). Also called *two-phase accounting*.
*Analogy:* a hotel blocks ₹5000 on your card at check-in and charges the real bill at check-out.

**Leak (of a reservation)** — A hold that is never settled, so its tokens stay blocked forever. We prevent it by settling in a `defer`, and tests check that `reserved` is 0 after every kind of ending.
*Analogy:* a library book that was never returned — nobody else can borrow it.

**`max_tokens` / `max_completion_tokens`** — The longest answer (in tokens) the model may write. When it is reached, the model stops and says `finish_reason: "length"`. The proxy lowers this number to what is left in the budget.

**Interface** — A Go type that lists methods, not data. Our proxy depends on a `Budget` interface (`Reserve`, `Settle`), not on the meter itself, so tests or a future Redis meter can plug in.
*Analogy:* a phone charger port — any charger that fits the shape works.

**Sentinel error / `errors.Is`** — A named error value (`ErrOverBudget`) that callers can test for, even after it has been wrapped with more detail via `fmt.Errorf("...: %w", err)`.

**Linter (golangci-lint)** — A tool that reads code without running it and points out bugs and style problems.
*Analogy:* a strict teacher checking your answer sheet before submission.

## Kubernetes (M3)

**Kubernetes** — Software that runs and manages many containers across many machines.
*Analogy:* a hostel warden who assigns rooms, restarts anyone who falls sick, and keeps the head-count right.

**Container image (Docker image)** — A packed box with our program and everything it needs, so it runs the same on any machine. Ours is built by the `Dockerfile`.
*Analogy:* a tiffin box — packed once at home, opened anywhere.

**Multi-stage build / distroless** — The Dockerfile builds the code in a big image that has Go, then copies only the finished binary into a tiny image with no shell and no package manager (`distroless`). Less inside means less to attack; our image is about 59 MB.
*Analogy:* you cook in a full kitchen, but carry only the tiffin to college.

**Pod** — The smallest thing Kubernetes runs: one or more containers that live and die together. Our proxy runs in one pod.

**Deployment** — Tells Kubernetes "keep N copies of this pod running". If the pod crashes, a new one is started.
*Analogy:* the warden's rule "room 12 always has one student" — if one leaves, another is put in.

**Service** — A fixed name and address in front of pods, because pods come and go with new IPs. The proxy reaches the fake LLM at `http://fakellm:9090` through a Service (this is *service discovery* via DNS).
*Analogy:* the hostel reception number — it stays the same even when the person on duty changes.

**Namespace** — A folder inside the cluster that keeps objects apart. Our pods run in `agent-budget`; TokenBudgets can live in any namespace, so team IDs look like `default/payments`.

**CRD (Custom Resource Definition)** — Teaches Kubernetes a new kind of object. We added `TokenBudget`, so a budget is just YAML and `kubectl get tb` works like `kubectl get pods`.
*Analogy:* adding a new form to the college office — once the form exists, anyone can fill one in.

**Spec vs. status** — `spec` is what *you* want ("limit 100"); `status` is what the system *reports* ("used 44, Ready=True"). You write spec; the controller writes status (through the separate *status subresource*, so the two never overwrite each other).
*Analogy:* the order you write on the slip vs. the "served / pending" stamp the counter puts on it.

**Controller / reconcile loop** — A program that keeps comparing "what the YAML says" with "what is real" and fixes the difference, again and again. Ours rebuilds the proxy's whole budget config from all TokenBudgets on every change.
*Analogy:* a thermostat — set 24 °C, it keeps checking and adjusting.

**Idempotent** — Doing it twice gives the same result as doing it once. A reconcile may run many times for one change, so it must be idempotent.
*Analogy:* pressing the lift button five times still brings one lift.

**Condition** — A standard status line with a type, True/False and a reason. Ours is `Ready`: `True / Applied` when the proxy enforces the budget, `False / Conflict` when another TokenBudget already uses an agent name or key.

**Generation / observedGeneration** — Kubernetes adds 1 to `metadata.generation` every time the spec changes. The controller copies the number it has applied into `status.observedGeneration`, so you can see whether your latest edit is live.

**Atomic swap** — The new config is built on the side and then put in place in one step (`atomic.Pointer`), so a request sees either the whole old config or the whole new one, never half of each.
*Analogy:* changing the menu board by hanging a new board, not by rubbing out one line at a time while people are reading.

**ServiceAccount and RBAC** — A ServiceAccount is the identity of a pod; RBAC (role-based access control) lists what that identity may do. Our proxy may read TokenBudgets in any namespace and update their status (a *ClusterRole*), and create and renew its leader-election Lease and events only in its own namespace (a *Role*) — nothing else (*least privilege*). `hack/check-rbac.sh` checks this on a live cluster.
*Analogy:* the canteen staff's ID card opens the store room, not the principal's office.

**NetworkPolicy** — A firewall rule for pods: which pods may open a connection to which. Ours lets only proxy pods (same namespace) reach Valkey's port; packets from any other pod are dropped. Kubernetes only stores the rule — the network plugin enforces it (kind's kindnet does; some plugins do not). It trusts labels, so anyone who may create pods in the namespace could copy the proxy's label: that is why Valkey also has a password (*defense in depth*). `hack/check-netpol.sh` checks it with throwaway pods.
*Analogy:* a guard at the store-room door who lets in only canteen staff — and the store room still has its own lock.

**Slowloris and timeouts** — A cheap attack: open many connections and send each request very slowly, a byte now and then, so the server keeps a worker waiting on every one. The proxy limits each stage: headers must arrive within 10 s, the body within 60 s (else `408`), and an idle kept-alive connection is closed after 2 minutes. It sets no limit on the answer, because a real LLM answer can take minutes.
*Analogy:* a shop counter where one customer counts out coins one at a time while the queue waits — so the shop sets a time to pay, not a time to cook.

**Pod Security Admission** — A gatekeeper built into Kubernetes. A label on the namespace (`pod-security.kubernetes.io/enforce: restricted`) makes Kubernetes refuse, before it starts, any pod there that could run as root, gain privileges or add Linux capabilities. All our pods already follow these rules (non-root user, `seccompProfile: RuntimeDefault`, `allowPrivilegeEscalation: false`, `capabilities: drop ALL`); the label makes sure a future change cannot quietly break them. `hack/check-podsecurity.sh` checks it.
*Analogy:* phones are collected at the exam-hall door — easier than catching someone using one inside.

**Liveness vs. readiness probe** — Kubernetes calls `/healthz` to ask "are you alive?" (no → restart the pod) and `/readyz` to ask "may I send you traffic?" (no → wait). Our `/readyz` says no until the first budget config is loaded, so no request is refused just because the proxy has not read the budgets yet.
*Analogy:* a shop that is open (alive) but still arranging the shelves (not ready).

**Control plane vs. data plane** — The control plane *decides* (Kubernetes API, our controller); the data plane *does the work* on every request (the proxy). A slow control plane must never slow down requests.
*Analogy:* the timetable office vs. the trains.

**kind** — "Kubernetes in Docker": a full cluster on your laptop, free. `make demo` starts one.

**kustomize** — Builds the full set of YAML from small pieces (`config/default` pulls in CRD, RBAC, proxy and fakellm). Built into `kubectl apply -k`.

**envtest** — Starts a real Kubernetes API server and etcd (its database) inside a test, without any nodes or pods. Our controller test uses it, so it checks real API behaviour quickly.
*Analogy:* practising driving in an empty ground — real car, no traffic.

**Flaky test** — A test that passes most times and fails sometimes for no code change. Ours failed when the laptop was very busy: the API server said *healthy* before it accepted our login, so installing the CRD got a `401`. The fix retries the start up to 3 times and logs each attempt.

## Observability (M4)

**Observability** — Being able to answer "what is happening inside?" from the outside, without adding new code each time. Three kinds of data: *logs* (one line per event), *metrics* (numbers over time) and *traces* (the story of one request).
*Analogy:* a hospital patient — the nurse's notes (logs), the heart-rate chart (metrics), and the full record of one operation (trace).

**Metric / counter** — A number that is measured again and again. A *counter* only goes up (tokens used, requests blocked); it restarts at 0 when the process restarts.
*Analogy:* the odometer of a bike.

**Label (attribute)** — Extra names on a number, so you can split it: tokens *for agent invoice-bot, team payments*. In OpenTelemetry they are called attributes.
*Analogy:* the columns of the register: name, class, date.

**Cardinality** — How many different label combinations exist. Each one is a separate line in Prometheus' memory. Labels must come from a small, known set (our agent names), never from free user input like a URL path — otherwise someone can send a million made-up paths and fill the memory (*cardinality explosion*).
*Analogy:* a register with one page per student is fine; one page per sentence a student says is not.

**Prometheus / scrape (pull)** — Prometheus is a database for metrics. Every 5 s it *pulls* the proxy's `GET /metrics` page (a *scrape*) and stores the numbers with a timestamp.
*Analogy:* the class monitor who walks around every period and writes down everyone's attendance.

**PromQL, `rate()`** — Prometheus' query language. `rate(x[1m])` = how fast counter `x` grew per second over the last minute; a drop to 0 (a restart) is treated as a reset, not as negative growth. `rate()` drops the metric name, which is why our dashboard labels input and output first before adding them.

**Trace and span** — A *trace* is the story of one request; a *span* is one step in it, with a start, an end and attributes. Our proxy makes one span per LLM call.
*Analogy:* a courier's tracking page (trace) and each line on it — "picked up 10:02, delivered 10:40" (span).

**OpenTelemetry (OTel)** — The open standard and libraries for making metrics and traces, so any tool can read them. We use its Go SDK.
**OTLP** — OpenTelemetry's wire format for sending data; we send traces over OTLP/HTTP to port `4318`.
*Analogy:* a standard plug socket — any OTel-speaking tool fits.

**Semantic conventions** — Agreed names for attributes, so every tool means the same thing by them: `gen_ai.usage.input_tokens`, `gen_ai.agent.name`. The GenAI ones are still "Development" (may change).
*Analogy:* everyone writing dates as DD-MM-YYYY.

**Push vs. pull** — Metrics are *pulled* by Prometheus; traces are *pushed* by the proxy to Jaeger. Pull is simple when the reader knows where you are; push suits many short events.

**Batching** — Spans are not sent one by one. They wait in a queue and a background worker sends them in bunches, so a request never waits for Jaeger; if the queue overflows, spans are dropped. One reason budgets never come from traces (D-001).
*Analogy:* the postman fills his bag and goes once, instead of one trip per letter.

**No-op** — "Do nothing" version of something. Without an OTLP endpoint the proxy uses a no-op tracer: the code still calls it, it costs (almost) nothing.

**Jaeger** — Stores traces and shows them in a web UI (port 16686).

**Grafana / dashboard / provisioning** — Grafana draws charts from Prometheus. *Provisioning* = Grafana reads its data sources and dashboards from files at start, so nobody has to click them together and the dashboard lives in git.
*Analogy:* restoring a phone from backup — every setting comes back by itself.

**Kustomize overlay / patch** — `config/observability` takes all of `config/default` and adds to it (new tools) or changes it (a *patch* that adds one env variable to the proxy), without copying the original files.
*Analogy:* the same house plan, with one extra room drawn on tracing paper laid on top.

**Port-forward** — `kubectl port-forward` opens a tunnel from a port on your laptop to a Service inside the cluster. `make kind-ports` opens four at once.

## Shared state across replicas (M5)

**Replica / scale out** — Running the same program as several copies (pods) so one can fail or be replaced while the others keep working.
*Analogy:* two cashiers instead of one — but they must share one register book, or a customer could spend their limit at each counter.

**Stateless vs. stateful** — A *stateless* program keeps nothing it needs later in its own memory, so any copy can answer any request (our proxy, with `BUDGET_STORE=valkey`). A *stateful* one owns data that must survive (Valkey).
*Analogy:* the cashiers are stateless; the register book is stateful.

**Valkey** — An in-memory key-value server, the Linux Foundation fork of Redis (BSD license). We keep each agent's and team's `used` and `reserved` in a Valkey *hash* (a small map under one key).

**Lua script (atomic)** — A small program sent to Valkey, which runs it from start to end with no other command in between. Our check ("is enough left?") and act ("hold it") run in one script, so two proxies cannot both take the last tokens.
*Analogy:* one clerk who checks the balance and writes the hold in the same breath, with the door locked.

**Lease / TTL (time to live)** — Something held only until it expires, unless renewed. Our reservations expire after `RESERVATION_TTL`; the leader's right to write status is a Kubernetes *Lease* it keeps renewing.
*Analogy:* a library book: if you do not return or renew it, it counts as gone and you pay for it.

**Sweeper** — A background loop (every 30 s, in every replica) that ends expired reservations and charges them in full.

**Exactly once** — Settle and the sweeper may both try to end the same reservation; Valkey's `ZREM` (remove from a sorted set) says "yes" to only one of them, and only that one charges.
*Analogy:* a ticket punched at the first counter cannot be used at the second.

**Leader election** — Copies pick one of them to do a job that must happen only once (here: writing TokenBudget status); if it dies, another takes over.
*Analogy:* everyone in class takes notes, but only the monitor writes the attendance register.

**AOF (append-only file)** — Valkey writes every change to the end of a file on disk and replays it after a restart. With `appendfsync everysec` the file reaches the disk once per second, so a crash can lose about 1 s.
*Analogy:* a diary written in pen — after a power cut you read it back from the first page.

**Eviction / `noeviction`** — When memory is full, a cache may delete keys (*evict*). For counters that would reset a budget, so we set `noeviction`: Valkey refuses new writes instead (→ `503`, fail closed).

**StatefulSet / PersistentVolumeClaim (PVC)** — A StatefulSet gives a pod a fixed name and its own disk (a PVC) that comes back when the pod is recreated; a Deployment's pods are interchangeable and have no disk of their own.
*Analogy:* a Deployment gives you any free hotel room; a StatefulSet gives you your own locker.

**Headless Service** — A Service with `clusterIP: None`: its DNS name returns every pod's address instead of one shared address. Prometheus uses one to read each proxy pod.
*Analogy:* the switchboard number gets you any agent; the staff list gives each agent's own extension.

**Deadline / timeout** — The longest time a call may take before it gives up. Every Valkey call has 2 s, so a request fails fast (`503`) instead of hanging when Valkey is down.

**Single point of failure (SPOF)** — A part whose failure stops the whole system. Our one Valkey pod is one: while it is down, every request gets `503`.

**Chaos testing** — Breaking things on purpose (killing pods, stopping Valkey) to check that the system behaves as claimed. `hack/prove-m5.sh` does this on kind.

## Budget periods (D-014)

**Budget period** — A budget can start again from zero every day or every month (`period: Day | Month`), counted in **UTC** so every server agrees on when a day starts. The proxy does not reset anything: it puts the date in each counter's name (`payments@2026-12-27`), so a new day simply reads a counter that does not exist yet, which is 0.
*Analogy:* a new page in the register book every day, with the date at the top — nobody has to rub out yesterday's page.

**Key expiry (TTL)** — Valkey can delete a key by itself at a set time (`PEXPIREAT`). Each dated counter gets an expiry one day after its period ends, so old pages throw themselves away.
*Analogy:* a bus ticket that is only valid until the end of the day.

**Injectable clock** — Code that asks "what time is it?" through a field it was given (`now func() time.Time`) instead of the system clock, so a test can jump to 23:59:59 and then past midnight in a millisecond.
*Analogy:* a stage clock the director can set to any time for a scene.

## The playground (D-015)

**XSS (cross-site scripting)** — An attack where text from someone else (here: a model's answer) is put into a page as HTML, so a hidden `<script>` in it runs in the visitor's browser. The playground only ever sets text with `textContent`, which shows `<script>` as plain characters, and a test fails if the page's script uses `innerHTML`.
*Analogy:* reading a letter out loud versus doing whatever the letter says.

**Content-Security-Policy (CSP)** — A response header that tells the browser which scripts and styles a page may load. Ours allows only the playground's own files, so even injected markup could not run a script from anywhere else.
*Analogy:* a guest list at the door: anyone not on it is not let in, whatever they claim.

**In-process call** — The playground does not open a network connection to the proxy; it hands a request straight to the proxy's handler inside the same program. Every check still runs, with no network hop.
*Analogy:* passing a form to the clerk at the next desk instead of posting it to the same office.

**Semaphore** — A fixed number of slots; work must take a slot before it starts and give it back after. The playground has 4 slots per pod, so a crowd cannot make one small machine answer 100 questions at once.
*Analogy:* a restaurant with 4 tables: the fifth group is told to come back in a few minutes.

## The front door (M6)

**Ingress / Gateway API** — Kubernetes objects that say how traffic from outside the cluster reaches Services inside: which hostname and path go to which Service. *Gateway API* is the newer, richer successor of *Ingress*. A **Gateway** is the entrance (its ports and certificates); an **HTTPRoute** is a rule like "`/v1` goes to the proxy".
*Analogy:* the Gateway is a building's main gate; HTTPRoutes are the signboards inside that send each visitor to the right room.

**Gateway controller (Envoy Gateway)** — The program that reads Gateways and HTTPRoutes and runs a real proxy (**Envoy**) that does what they say. The YAML alone does nothing without it. We chose Envoy Gateway because ingress-nginx, the most used Ingress controller, was retired in March 2026 ([D-012](DECISIONS.md)).
*Analogy:* the signboards are only paint; the guard at the gate (Envoy) is the one who actually sends people the right way.

**TLS certificate / CA** — A certificate proves "this server really is `agent-budget.test`", signed by a **CA** (certificate authority) that the client already trusts. With it, everything between the agent and the gateway is encrypted (HTTPS), so a virtual key can never be read on the way.
*Analogy:* a passport (certificate) is trusted because a government (CA) issued it; a passport you printed yourself is trusted by nobody.

**cert-manager / Let's Encrypt / ACME** — cert-manager runs in the cluster, asks a CA for certificates and renews them before they expire. *Let's Encrypt* is a free public CA; *ACME* is the protocol it speaks: it checks you control the hostname by asking for a file at `http://<host>/.well-known/acme-challenge/…` (*HTTP-01*). On kind we use our own small CA instead, because Let's Encrypt cannot reach a laptop.

**OAuth login (oauth2-proxy)** — Instead of keeping its own passwords, a site sends you to GitHub to log in; GitHub sends you back with proof of who you are. *oauth2-proxy* does this in front of apps that have no such login (`/budgets`, `/metrics`) and only lets listed GitHub users through. It remembers you with an encrypted cookie.
*Analogy:* a club that lets you in when you show your college ID card, instead of handing out its own cards.

**Rate limit** — At most N requests per second; the rest get `429` straight away. *Local* means each Envoy pod counts on its own. It protects the proxy and Valkey from floods; it is not a budget.
*Analogy:* a turnstile that lets only 20 people per second through, whoever they are.

**Request timeout** — How long the gateway waits for an answer before giving up (`504`). Envoy's default is 15 s, too short for LLM answers, so `/v1` gets 10 minutes.

## Coming in later milestones

**kagent** — An open-source project for running AI agents on Kubernetes; our planned first integration.
