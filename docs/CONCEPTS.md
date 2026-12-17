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

**Check-then-act** — Checking a condition and acting on it as two separate steps; the world can change in between. Our budget check is check-then-act, which is why the limit is *soft*.
*Analogy:* you check the cinema app — 1 seat left — but by the time you pay, someone else booked it.

**Interface** — A Go type that lists methods, not data. Our proxy depends on a `Budget` interface (`Allow`, `Record`), not on the meter itself, so tests or a future Redis meter can plug in.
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

**ServiceAccount and RBAC** — A ServiceAccount is the identity of a pod; RBAC (role-based access control) lists what that identity may do. Our proxy may only read TokenBudgets and update their status — nothing else (*least privilege*).
*Analogy:* the canteen staff's ID card opens the store room, not the principal's office.

**Liveness vs. readiness probe** — Kubernetes calls `/healthz` to ask "are you alive?" (no → restart the pod) and `/readyz` to ask "may I send you traffic?" (no → wait). Our `/readyz` says no until the first budget config is loaded, so no request is refused just because the proxy has not read the budgets yet.
*Analogy:* a shop that is open (alive) but still arranging the shelves (not ready).

**Control plane vs. data plane** — The control plane *decides* (Kubernetes API, our controller); the data plane *does the work* on every request (the proxy). A slow control plane must never slow down requests.
*Analogy:* the timetable office vs. the trains.

**kind** — "Kubernetes in Docker": a full cluster on your laptop, free. `make demo` starts one.

**kustomize** — Builds the full set of YAML from small pieces (`config/default` pulls in CRD, RBAC, proxy and fakellm). Built into `kubectl apply -k`.

**envtest** — Starts a real Kubernetes API server and etcd (its database) inside a test, without any nodes or pods. Our controller test uses it, so it checks real API behaviour quickly.
*Analogy:* practising driving in an empty ground — real car, no traffic.

**Flaky test** — A test that passes most times and fails sometimes for no code change. Ours failed when the laptop was very busy: the API server said *healthy* before it accepted our login, so installing the CRD got a `401`. The fix retries the start up to 3 times and logs each attempt.

## Coming in later milestones

**OpenTelemetry, Jaeger, Prometheus, Grafana** — Standard tools for traces (the story of one request), metrics (numbers over time) and dashboards (charts).

**kagent** — An open-source project for running AI agents on Kubernetes; our planned first integration.
