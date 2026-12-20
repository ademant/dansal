# dansal — Dance Event Management System

**Open-source calendar and event platform for folk and social dance communities**

[![License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.27%2B-blue)](https://go.dev/)
[![SQLite](https://img.shields.io/badge/database-SQLite-blue)](https://sqlite.org/)

dansal helps dance communities organize, publish and discover events — from bal-folk and fest-noz to workshops, festivals and open sessions. It is self-hosted and connected to the fediverse.

## ✨ What dansal offers

- 🗺️ **Find events**: map, weekly calendar and list of upcoming events, filtered by type, dance style, town or region
- 📅 **Manage events**: balls, workshops, festivals and multi-day events with timetables, recurring series, venues with rooms, musicians and instructors
- 🔄 **Import automatically**: iCal, JSON and RSS feeds and fediverse accounts, with duplicate detection and optional review
- 📌 **Community board** on every event: ride sharing, accommodation, tickets, lost & found — no account needed
- 🌐 **Fediverse**: every organization can be followed via ActivityPub (Mastodon, Mobilizon, …); announcements in Telegram and Matrix
- 🧩 **Embed and display**: widgets for other websites, full-screen monitor mode, posters and printable timetables
- 🎟️ **Booking**: optional registration with capacity and pricing
- 🌍 **12 languages**, mobile-friendly, privacy-friendly

## 📐 Architecture

![dansal architecture overview](docs/architecture.svg)

The REST API (`dansal`) holds all data; the web frontend (`dansal-web`, also the fediverse side) and the web admin UI (`dansal-webmin`) are its clients, and `dansal-doc` serves each instance's help pages. Everything runs behind nginx on one host, with SQLite as the database.

## 📖 Learn more

- **[GitHub wiki](https://github.com/ademant/dansal/wiki)** (German): how dansal works — architecture, data structure, import and export, spam protection, administration
- [docs/](docs/README.md): visitor, user, admin and developer guides, [API reference](docs/reference/API.md), [FEDERATION.md](FEDERATION.md) for fediverse implementers

## 🔧 Quick start

Prebuilt `.deb` packages are attached to the [GitHub releases](https://github.com/ademant/dansal/releases). To build from source:

```bash
make build                      # needs Go 1.27+
sudo scripts/install-instance   # interactive: ports, domain, mail, …
sudo make deploy INSTANCE=dev
```

Full installation and configuration: [Admin Guide](docs/guides/ADMIN_GUIDE.md).

## 🤝 Contributing & support

Code, translations and documentation are welcome — see [CONTRIBUTING.md](CONTRIBUTING.md). Bugs and ideas: [GitHub Issues](https://github.com/ademant/dansal/issues), [Discussions](https://github.com/ademant/dansal/discussions).

## 📜 License

[MIT License](LICENSE) — Copyright © 2026 ademant and dansal contributors
