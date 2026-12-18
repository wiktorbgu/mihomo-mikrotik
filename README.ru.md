
<p align="center">
  <img src="https://raw.githubusercontent.com/MetaCubeX/mihomo/Meta/docs/logo.png" width="120" alt="Логотип Mihomo">
</p>

<h3 align="center">
  Высокопроизводительный многопротокольный прокси-клиент Mihomo (Clash Meta) в Docker, оптимизированный для MikroTik RouterOS v7.
</h3>

<p align="center">
  Русский | <a href="README.md">English</a>
</p>

<p align="center">
  <a href="https://hub.docker.com/r/wiktorbgu/mihomo-mikrotik">
    <img src="https://img.shields.io/docker/pulls/wiktorbgu/mihomo-mikrotik?style=flat-square&logo=docker&logoColor=white" alt="Загрузки Docker">
  </a>
  <a href="https://hub.docker.com/r/wiktorbgu/mihomo-mikrotik">
    <img src="https://img.shields.io/docker/stars/wiktorbgu/mihomo-mikrotik?style=flat-square&logo=docker&logoColor=white" alt="Звёзды Docker">
  </a>
  <a href="https://github.com/wiktorbgu/mihomo-mikrotik">
    <img src="https://img.shields.io/github/stars/wiktorbgu/mihomo-mikrotik?style=flat-square&logo=github" alt="Звёзды GitHub">
  </a>
  <a href="https://t.me/it_network_people">
    <img src="https://img.shields.io/badge/Telegram-Community-purple?style=flat-square&logo=telegram&logoColor=white" alt="Сообщество Telegram">
  </a>
  <a href="https://telegra.ph/Youre-making-the-world-a-better-place-11-24">
    <img src="https://img.shields.io/badge/Donate-Support%20the%20Developer-green?style=flat-square&logo=heart&logoColor=white" alt="Поддержать разработчика">
  </a>
</p>

### 📚 Документация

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
  <a href="https://wiki.metacubex.one/ru/config/">
    <img src="https://img.shields.io/badge/Mihomo-Документация-2196F3?style=for-the-badge&logo=readthedocs&logoColor=white" alt="Документация Mihomo">
  </a>
</p>

## 🐳 Варианты сборок Docker

Все стандартные варианты сборки используют минимальный образ на базе BusyBox, содержащий только необходимые компоненты. Это позволяет отказаться от полноценного слоя операционной системы и уменьшить размер контейнера.

💾 Размер на диске указан для платформы arm64.

| Сборка          | 💾 Размер на диске | Docker tag   | Описание                                        |
| :-------------- | -----------------: | :----------- | :---------------------------------------------- |
| 👀 Standard     |          **50 МБ** | `latest`     | Рекомендуется большинству пользователей         |
| 🌚 gVisor       |          **59 МБ** | `gvisor`     | Поддержка gVisor                                |
| 🐧 Alpine       |          **72 МБ** | `alpine`     | Образ на базе полноценной Alpine Linux с gVisor |
| 🔥 UPX          |          **19 МБ** | `upx`        | Уменьшенный размер благодаря UPX                |
| 🔥 UPX + gVisor |          **21 МБ** | `upx-gvisor` | UPX-сжатие и поддержка gVisor                   |

Дополнительно доступен вариант на базе Alpine для тех, кому нужна полноценная среда ОС внутри контейнера. Он не использует UPX-сжатие.

Для `armv5` собирается отдельный образ на базе `debian:trixie-slim` со встроенной поддержкой gVisor.

### Какой вариант выбрать?

- **Standard (`latest`)** — рекомендуется большинству пользователей.
- **gVisor** — если нужна поддержка gVisor, в частности для исходящего трафика Tailscale.
- **UPX** — если важно минимизировать размер образа и занимаемое место на диске.
- **UPX + gVisor** — если нужны обе возможности одновременно.
- **Alpine (`alpine`)** — если вы предпочитаете полноценную среду ОС внутри контейнера.

**Рекомендация:** выбирайте Standard (`latest`), если у устройства мало RAM, важна предсказуемая производительность или вы запускаете несколько экземпляров.

UPX стоит выбирать, когда уменьшение размера образа и экономия места на диске важнее возможных дополнительных затрат памяти и CPU.

Сравнивайте потребление ресурсов на целевом устройстве под вашей обычной нагрузкой.

**Зачем нужен gVisor?**

Его основное назначение — поддержка исходящего трафика Tailscale. Сам Mihomo по умолчанию использует собственный IP stack `mips`, поэтому большинству пользователей отдельная сборка с gVisor не требуется.
