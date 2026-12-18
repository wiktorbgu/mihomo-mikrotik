
<p align="center">
  <img src="https://raw.githubusercontent.com/MetaCubeX/mihomo/Meta/docs/logo.png" width="120" alt="Mihomo Logo">
</p>

<h3 align="center">
  A high-performance, multi-protocol Mihomo (Clash Meta) proxy client in Docker, optimized for MikroTik RouterOS v7.
</h3>

<p align="center">
  <a href="README.ru.md">Русский</a> | English
</p>

<p align="center">
  <a href="https://hub.docker.com/r/wiktorbgu/mihomo-mikrotik">
    <img src="https://img.shields.io/docker/pulls/wiktorbgu/mihomo-mikrotik?style=flat-square&logo=docker&logoColor=white" alt="Docker Pulls">
  </a>
  <a href="https://hub.docker.com/r/wiktorbgu/mihomo-mikrotik">
    <img src="https://img.shields.io/docker/stars/wiktorbgu/mihomo-mikrotik?style=flat-square&logo=docker&logoColor=white" alt="Docker Stars">
  </a>
  <a href="https://github.com/wiktorbgu/mihomo-mikrotik">
    <img src="https://img.shields.io/github/stars/wiktorbgu/mihomo-mikrotik?style=flat-square&logo=github" alt="GitHub Stars">
  </a>
  <a href="https://t.me/it_network_people">
    <img src="https://img.shields.io/badge/Telegram-Community-purple?style=flat-square&logo=telegram&logoColor=white" alt="Telegram Community">
  </a>
  <a href="https://telegra.ph/Youre-making-the-world-a-better-place-11-24">
    <img src="https://img.shields.io/badge/Donate-Support%20the%20Developer-green?style=flat-square&logo=heart&logoColor=white" alt="Donate">
  </a>
</p>

### 📚 Documentation

<p>
  <a href="https://hub.docker.com/r/wiktorbgu/mihomo-mikrotik">
    <img src="https://img.shields.io/badge/Docker%20Hub-Image%20%26%20Usage-2496ED?style=for-the-badge&logo=docker&logoColor=white" alt="Docker Hub">
  </a>
</p>

<p>
  <a href="https://github.com/wiktorbgu/mihomo-mikrotik/wiki">
    <img src="https://img.shields.io/badge/GitHub-Wiki-181717?style=for-the-badge&logo=github&logoColor=white" alt="GitHub Wiki">
  </a>
</p>

<p>
  <a href="https://wiki.metacubex.one/en/config/">
    <img src="https://img.shields.io/badge/Mihomo-Documentation-2196F3?style=for-the-badge&logo=readthedocs&logoColor=white" alt="Mihomo Documentation">
  </a>
</p>

## 🐳 Docker Build Variants

All standard build variants are based on a minimal BusyBox-based image with only the required components, avoiding the overhead of a full OS layer and reducing the overall container size.

💾 Disk size is measured on the arm64 platform.

| Build           | 💾 Disk Usage | Docker Tag   | Description                               |
| :-------------- | ------------: | :----------- | :---------------------------------------- |
| 👀 Standard     |     **50 MB** | `latest`     | Recommended for most users                |
| 🌚 gVisor       |     **59 MB** | `gvisor`     | gVisor support                            |
| 🐧 Alpine       |     **72 MB** | `alpine`     | Full Alpine Linux-based image with gVisor |
| 🔥 UPX          |     **19 MB** | `upx`        | Reduced size with UPX                     |
| 🔥 UPX + gVisor |     **21 MB** | `upx-gvisor` | UPX compression with gVisor support       |

An additional Alpine-based variant is available for users who prefer a full OS environment inside the container. It is not UPX-compressed.

For `armv5`, a separate image is built on `debian:trixie-slim` with gVisor support integrated.

### Which variant should I choose?

- **Standard (`latest`)** — recommended for most users.
- **gVisor** — if you need gVisor support, especially for outbound Tailscale.
- **UPX** — if minimizing disk usage is important.
- **UPX + gVisor** — if you need both features.
- **Alpine (`alpine`)** — if you prefer a full OS environment inside the container.

**Recommendation:** Choose Standard (`latest`) if your device has limited RAM, predictable performance is important, or you run multiple instances.

UPX is worth considering when reducing image size and disk usage is more important than the potential additional RAM and CPU overhead.

Compare resource consumption on your target device under your typical workload.

**Why is gVisor needed?**

Its primary purpose is to support outbound Tailscale traffic. Mihomo itself uses its own `mips` IP stack by default, so most users do not need a separate build with gVisor.
