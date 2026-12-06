# GPU and local AI services on the oak box

How the oak box was given a GPU and set up to run Whisper (speech to text),
a small LLM and embeddings for the apps it hosts. Done on 2026-12-06.

## The result

| Service | Image | Listens on | What it serves |
|---|---|---|---|
| `ollama` | `ollama/ollama` (0.40.21) | `10.200.0.1:11434` | chat LLM `qwen3:4b`, embeddings `nomic-embed-text` (768 dims) |
| `whisper` | `ghcr.io/speaches-ai/speaches:latest-cuda` | `10.200.0.1:8000` | OpenAI-compatible speech to text, model `deepdml/faster-whisper-large-v3-turbo-ct2` |

`10.200.0.1` is the host's address on `oak0`, the bridge every microVM sits
on. Apps reach the services over plain HTTP; nothing is published on the LAN
or through the Cloudflare tunnel. There is **no authentication**: every
microVM on the box can call them.

Measured on a GTX 1650 (4 GB):

| Workload | Speed | GPU memory |
|---|---|---|
| Whisper large-v3-turbo, int8 | 220 s of audio in 22 s, about 10x real time | 1.1 GB |
| Whisper large-v3-turbo, float16 (the default) | 220 s in 83 s, about 2.7x | 2.2 GB |
| `qwen3:4b`, alone | 24.7 tokens/s | 2.5 GB, about 15% spills to CPU |

## Hardware

- GPU: NVIDIA GeForce GTX 1650 (TU117, 4 GB, compute capability 7.5, 75 W,
  no tensor cores). It replaced the previous card.
- The power supply was replaced the same day; the old one was the lead suspect
  for the box powering off under load.
- Under a 3-minute combined Whisper + LLM load test: GPU peaked at 52 W and
  63 °C, CPU at 58 °C, and the box stayed up with no kernel or GPU errors.

## Steps

All commands run on the box (`ssh oak@<oak-lan-ip>`) with sudo.

### 1. Find the box on the LAN

The box gets its address from DHCP, and it moved to a new one while it was
off; its old address went to another device. If it moves again:

```sh
nmap -Pn -p 22 --open <lan-subnet>
```

A DHCP reservation in the router for the MAC of its network card (`enp8s0`)
stops it moving. tron's ops monitor (`~/bin/tron-ops-monitor`,
`OAK_LAN_IP`) was pointed at the new address.

### 2. Hardware sensors

```sh
apt-get install -y lm-sensors
sensors-detect --auto
echo nct6775 > /etc/modules-load.d/sensors.conf   # board sensor chip at boot
sensors
```

The CPU reads as `k10temp` / `Tctl`. On the board chip (`nct6793`), only
`CPUTIN` and `fan2` are meaningful; the voltages are unscaled and the
`SYSTIN`/`AUXTIN`/`TSI2..7` readings are unconnected inputs.

### 3. NVIDIA driver

Secure Boot is disabled, so no key enrolment is needed. The box is headless,
so it gets the headless variant of the driver Ubuntu recommends:

```sh
apt-get update            # the lists were stale; the install 404'd without this
apt-get install -y nvidia-headless-595-open nvidia-utils-595
systemctl reboot          # restarts every microVM; nouveau is blacklisted by the package
nvidia-smi                # GeForce GTX 1650, 4096 MiB, driver 595.112.07
```

### 4. NVIDIA container toolkit (CDI)

The toolkit is not in Ubuntu's archive, so it comes from NVIDIA's repository:

```sh
curl -fsSL https://nvidia.github.io/libnvidia-container/gpgkey \
  | gpg --dearmor -o /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg
curl -fsSL https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list \
  | sed 's#deb https://#deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://#g' \
  > /etc/apt/sources.list.d/nvidia-container-toolkit.list
apt-get update && apt-get install -y nvidia-container-toolkit
```

Containers get the GPU through CDI (`--device nvidia.com/gpu=all`), which
Docker 29 supports natively. That means no change to `/etc/docker/daemon.json`
and no Docker restart, which would also restart the panel. The toolkit's
`nvidia-cdi-refresh` unit writes `/var/run/cdi/nvidia.yaml` and rewrites it
when the driver changes. Check it with:

```sh
nvidia-ctk cdi list
docker run --rm --device nvidia.com/gpu=all ubuntu:24.04 nvidia-smi
```

### 5. Ollama

```sh
docker run -d --name ollama --restart unless-stopped \
  --device nvidia.com/gpu=all \
  -v ollama:/root/.ollama \
  -p 10.200.0.1:11434:11434 \
  ollama/ollama:latest

curl http://10.200.0.1:11434/api/pull -d '{"model":"qwen3:4b","stream":false}'
curl http://10.200.0.1:11434/api/pull -d '{"model":"nomic-embed-text","stream":false}'
```

Binding to `10.200.0.1` is safe at boot: `oak0` is a systemd-networkd bridge
with `ConfigureWithoutCarrier=yes`, so the address exists before Docker
starts. The host's input chain accepts traffic from `oak*`, so microVMs can
reach it.

### 6. Whisper (speaches)

```sh
docker run -d --name whisper --restart unless-stopped \
  --device nvidia.com/gpu=all \
  -e WHISPER__COMPUTE_TYPE=int8 \
  -e GRADIO_ANALYTICS_ENABLED=False -e HF_HUB_DISABLE_TELEMETRY=1 -e DO_NOT_TRACK=1 \
  -v whisper-hf:/home/ubuntu/.cache/huggingface \
  -p 10.200.0.1:8000:8000 \
  ghcr.io/speaches-ai/speaches:latest-cuda

curl -X POST http://10.200.0.1:8000/v1/models/deepdml/faster-whisper-large-v3-turbo-ct2
```

`int8` is about 4x faster than the default float16 on this card, which has no
tensor cores. The telemetry variables stop the image from calling home to
Gradio and Hugging Face on every start.

### 7. Verify from inside a microVM

```sh
oak ssh fitlock -- sh -c 'wget -qO- http://10.200.0.1:11434/api/version; wget -qO- http://10.200.0.1:8000/health'
```

## Using it from an app

```sh
# speech to text (OpenAI-compatible)
curl http://10.200.0.1:8000/v1/audio/transcriptions \
  -F model=deepdml/faster-whisper-large-v3-turbo-ct2 -F file=@audio.wav

# chat
curl http://10.200.0.1:11434/api/chat -d '{"model":"qwen3:4b","stream":false,
  "messages":[{"role":"user","content":"Resuma este texto: ..."}]}'

# embeddings
curl http://10.200.0.1:11434/api/embed -d '{"model":"nomic-embed-text","input":"texto"}'
```

Ollama also serves an OpenAI-compatible API at `http://10.200.0.1:11434/v1`,
so SDKs that take a base URL work with both services.

## Known limits

- **The two services share 4 GB.** When Whisper is busy, Ollama cannot fit
  `qwen3:4b` on the GPU and runs most of it on the CPU: in the load test the
  LLM finished only 3 replies in 3 minutes and the box load reached 8. If both
  need to run at once, use a smaller chat model (for example `qwen3:1.7b`) or
  queue the jobs.
- **`qwen3:4b` ignored `"think": false`** in a test and put its reasoning in
  the answer. Check this before relying on clean output; a non-thinking
  model or tag avoids it.
- **No authentication.** Any microVM can call the services. Fine while every
  app on the box is yours; add a token-checking proxy before hosting anything
  else.
- **Unpinned images.** Both run `latest`. The digests running on 2026-12-06:
  - `ollama/ollama@sha256:8079c3b9ed3c128e1eb2f5f59157f5ad895b7050eb8a9fcd4c06f496b282c3fd`
  - `ghcr.io/speaches-ai/speaches@sha256:6ec12ebf890a17e0d4b242a8ba9e0eb1fb836e60e8a3c857aea9838d541579ac`
- **Nothing in the repo recreates them.** The containers survive reboots
  (`--restart unless-stopped`), but if they are removed, recreate them with
  the commands above.
