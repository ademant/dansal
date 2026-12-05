package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"text/tabwriter"
)

type telegramCfg struct {
	BotToken string           `json:"bot_token"`
	BotName  string           `json:"bot_name"`
	Channel  *telegramChannel `json:"channel,omitempty"`
}

// telegramChannel is the instance group (#1944); Status is output only.
type telegramChannel struct {
	ChatID  string `json:"chat_id"`
	Lang    string `json:"lang"`
	Enabled bool   `json:"enabled"`
	Status  *struct {
		LastPostAt string `json:"last_post_at,omitempty"`
		LastError  string `json:"last_error,omitempty"`
	} `json:"status,omitempty"`
}

type matrixCfg struct {
	Homeserver     string `json:"homeserver"`
	AccessTokenSet bool   `json:"has_token"`
}

type heartbeatChannelStatus struct {
	Configured  bool   `json:"configured"`
	OK          bool   `json:"ok"`
	LastChecked string `json:"last_checked"`
	Error       string `json:"error,omitempty"`
}

type heartbeatStatus struct {
	Email    heartbeatChannelStatus `json:"email"`
	Telegram heartbeatChannelStatus `json:"telegram"`
	Matrix   heartbeatChannelStatus `json:"matrix"`
	Group    heartbeatChannelStatus `json:"telegram_group"`
}

func cmdTelegramShow(_ []string) {
	resp := send(socketPath, request{Cmd: "telegram-get"})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var cfg telegramCfg
	json.Unmarshal(resp.Data, &cfg)
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "bot_token\t%s\n", cfg.BotToken)
	fmt.Fprintf(tw, "bot_name\t%s\n", cfg.BotName)
	if c := cfg.Channel; c != nil {
		fmt.Fprintf(tw, "channel_chat_id\t%s\n", c.ChatID)
		fmt.Fprintf(tw, "channel_lang\t%s\n", c.Lang)
		fmt.Fprintf(tw, "channel_enabled\t%v\n", c.Enabled)
		if s := c.Status; s != nil {
			if s.LastPostAt != "" {
				fmt.Fprintf(tw, "channel_last_post\t%s\n", s.LastPostAt)
			}
			if s.LastError != "" {
				fmt.Fprintf(tw, "channel_last_error\t%s\n", s.LastError)
			}
		}
	}
	tw.Flush()
}

func cmdTelegramSet(args []string) {
	fs := flag.NewFlagSet("telegram-set", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["telegram-set"]) }
	token := fs.String("token", "", "Telegram bot token")
	name := fs.String("name", "", "Telegram bot name")
	chatID := fs.String("channel-chat-id", "", "group chat id")
	lang := fs.String("channel-lang", "", "group message language")
	enabled := fs.Bool("channel-enabled", false, "post events in the group")
	fs.Parse(args)
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if len(given) == 0 {
		die("at least one flag is required (see telegram-set --help)")
	}
	req := request{Cmd: "telegram-set", TelegramBotToken: *token, TelegramBotName: *name}
	if given["channel-chat-id"] || given["channel-lang"] || given["channel-enabled"] {
		// The socket replaces the whole group block: start from the current one.
		cur := send(socketPath, request{Cmd: "telegram-get"})
		if !cur.OK {
			die("%s", cur.Error)
		}
		var cfg telegramCfg
		json.Unmarshal(cur.Data, &cfg)
		ch := telegramChannel{}
		if cfg.Channel != nil {
			ch = telegramChannel{ChatID: cfg.Channel.ChatID, Lang: cfg.Channel.Lang, Enabled: cfg.Channel.Enabled}
		}
		if given["channel-chat-id"] {
			ch.ChatID = *chatID
		}
		if given["channel-lang"] {
			ch.Lang = *lang
		}
		if given["channel-enabled"] {
			ch.Enabled = *enabled
		}
		req.TelegramChannel = &ch
	}
	resp := send(socketPath, req)
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Println("Telegram settings updated.")
	cmdTelegramShow(nil)
}

func cmdMatrixShow(_ []string) {
	resp := send(socketPath, request{Cmd: "matrix-get"})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var cfg matrixCfg
	json.Unmarshal(resp.Data, &cfg)
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "homeserver\t%s\n", cfg.Homeserver)
	tokenSet := "no"
	if cfg.AccessTokenSet {
		tokenSet = "yes"
	}
	fmt.Fprintf(tw, "access_token_set\t%s\n", tokenSet)
	tw.Flush()
}

func cmdMatrixSet(args []string) {
	fs := flag.NewFlagSet("matrix-set", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["matrix-set"]) }
	homeserver := fs.String("homeserver", "", "Matrix homeserver URL")
	token := fs.String("token", "", "Matrix access token")
	fs.Parse(args)
	if *homeserver == "" && *token == "" {
		die("at least one flag is required (see matrix-set --help)")
	}
	resp := send(socketPath, request{
		Cmd:               "matrix-set",
		MatrixHomeserver:  *homeserver,
		MatrixAccessToken: *token,
	})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Println("Matrix settings updated.")
	cmdMatrixShow(nil)
}

func cmdMatrixLogin(args []string) {
	fs := flag.NewFlagSet("matrix-login", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["matrix-login"]) }
	homeserver := fs.String("homeserver", "", "Matrix homeserver URL")
	username := fs.String("username", "", "Matrix username")
	password := fs.String("password", "", "Matrix password (prompted if omitted)")
	fs.Parse(args)
	if *homeserver == "" || *username == "" {
		die("--homeserver and --username are required")
	}
	pw := *password
	if pw == "" {
		b, err := promptPassword("Matrix password: ")
		if err != nil {
			die("prompt: %v", err)
		}
		pw = string(b)
	}
	resp := send(socketPath, request{
		Cmd:              "matrix-login",
		MatrixHomeserver: *homeserver,
		MatrixUsername:   *username,
		MatrixPassword:   pw,
	})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Println("Matrix login successful. Access token stored.")
}

func cmdHeartbeatShow(_ []string) {
	resp := send(socketPath, request{Cmd: "heartbeat-get"})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var status heartbeatStatus
	json.Unmarshal(resp.Data, &status)
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	printChannel := func(name string, ch heartbeatChannelStatus) {
		state := "ok"
		if !ch.Configured {
			state = "not configured"
		} else if !ch.OK {
			state = "fail"
		}
		errStr := ""
		if ch.Error != "" {
			errStr = "  (" + ch.Error + ")"
		}
		fmt.Fprintf(tw, "%s\t%s%s\n", name, state, errStr)
	}
	printChannel("email", status.Email)
	printChannel("telegram", status.Telegram)
	printChannel("matrix", status.Matrix)
	printChannel("telegram group", status.Group)
	tw.Flush()
}

func cmdHeartbeatSet(args []string) {
	fs := flag.NewFlagSet("heartbeat-set", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["heartbeat-set"]) }
	interval := fs.Int("interval", 0, "heartbeat check interval in minutes")
	fs.Parse(args)
	if *interval <= 0 {
		die("--interval must be a positive number of minutes")
	}
	resp := send(socketPath, request{
		Cmd:                   "heartbeat-set",
		HeartbeatIntervalMins: *interval,
	})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Printf("Heartbeat interval set to %d minutes.\n", *interval)
}

func cmdTimezoneShow(_ []string) {
	resp := send(socketPath, request{Cmd: "timezone-get"})
	if !resp.OK {
		die("%s", resp.Error)
	}
	var data map[string]string
	json.Unmarshal(resp.Data, &data)
	fmt.Printf("Timezone: %s\n", data["timezone"])
}

func cmdTimezoneSet(args []string) {
	fs := flag.NewFlagSet("timezone-set", flag.ExitOnError)
	fs.Usage = func() { fmt.Println(commandHelp["timezone-set"]) }
	tz := fs.String("tz", "", "IANA time zone name")
	fs.Parse(args)
	if *tz == "" {
		die("--tz is required")
	}
	resp := send(socketPath, request{Cmd: "timezone-set", Timezone: *tz})
	if !resp.OK {
		die("%s", resp.Error)
	}
	fmt.Printf("Timezone set to %s.\n", *tz)
}
