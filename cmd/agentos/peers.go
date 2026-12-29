package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/engine"
	"github.com/shubham-sri/agentos/internal/remote"
	"github.com/shubham-sri/agentos/internal/store"
)

func cards(sb *config.Sandbox, asTOML bool) error {
	if len(sb.Serve.Agents) == 0 {
		return errors.New("no agent is open to others; add [serve] to sandbox.toml")
	}
	if asTOML {
		text, err := remote.CardsTOML(sb)
		fmt.Print(text)
		return err
	}
	for _, a := range sb.Agents {
		if slices.Contains(sb.Serve.Agents, a.Name) {
			data, err := json.MarshalIndent(remote.Card(sb.Serve, a), "", "  ")
			if err != nil {
				return err
			}
			fmt.Println(string(data))
		}
	}
	return nil
}

// show prints a card. Its text comes from someone else, so it goes through out.
func show(out *engine.Output, f *remote.Fetched, p config.Peer) {
	out.Line("card", "name: "+f.Card.Name)
	out.Line("card", "description: "+f.Card.Description)
	for _, s := range f.Card.Skills {
		out.Line("card", "skill: "+s.Name+": "+s.Description)
	}
	out.Line("card", "messages go to: "+p.URL+" ("+p.Transport+")")
	out.Line("card", "fingerprint: "+f.SHA256)
}

func peers(ctx context.Context, sb *config.Sandbox, st *store.Store, out *engine.Output, file string, args []string, in config.Peer) error {
	switch {
	case len(args) == 0:
		if len(sb.Peers) == 0 {
			fmt.Println("no peers; add one with agentos peers add <address> --name <name>")
		}
		for _, p := range sb.Peers {
			out.Line(p.Name, p.URL+" ("+p.Transport+") "+p.Description)
		}
		return nil
	case len(args) == 2 && args[0] == "add":
		if in.Name == "" {
			return errors.New("--name: say what your agents should call it")
		}
		f, err := remote.Fetch(ctx, args[1], in.CAFile)
		if err != nil {
			return err
		}
		p, err := f.Peer(in.Name)
		if err != nil {
			return err
		}
		p.KeyEnv = in.KeyEnv
		if in.CAFile != "" {
			if p.CAFile, err = filepath.Abs(in.CAFile); err != nil {
				return err
			}
		}
		show(out, f, p)
		if err := add(file, "\n"+remote.TOML(p)); err != nil {
			return err
		}
		fmt.Printf("\nAdded to %s. Now let an agent use it: access = { can_message = [%q] }\n", file, p.Name)
		return nil
	case len(args) == 2 && args[0] == "approve":
		i := slices.IndexFunc(sb.Peers, func(p config.Peer) bool { return p.Name == args[1] })
		if i < 0 || sb.Peers[i].CardURL == "" {
			return fmt.Errorf("there is no peer named %q with a card", args[1])
		}
		p := sb.Peers[i]
		f, err := remote.Fetch(ctx, p.CardURL, p.CAFile)
		if err != nil {
			return err
		}
		if in.CardSHA256 != f.SHA256 {
			now, err := f.Peer(p.Name)
			if err != nil {
				return err
			}
			show(out, f, now)
			if now.URL != p.URL || now.Transport != p.Transport || now.Tenant != p.Tenant {
				out.Line("warning", "it names another address than sandbox.toml. Messages keep going to "+p.URL+" until you change that")
			}
			fmt.Printf("\nTo accept it: agentos peers approve %s --card %s\n", p.Name, f.SHA256)
			return nil
		}
		if err := st.Set(remote.CardKey(p.Name), f.SHA256); err != nil {
			return err
		}
		fmt.Printf("accepted. To keep it for a new copy of this sandbox, set card_sha256 = %q for %s in %s\n", f.SHA256, p.Name, file)
		return nil
	}
	return errors.New("use: agentos peers, agentos peers add <address> --name <name>, or agentos peers approve <name>")
}

// add puts text at the end of sandbox.toml, unless the file would stop working.
func add(file, text string) error {
	old, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	info, err := os.Stat(file)
	if err != nil {
		return err
	}
	if err := os.WriteFile(file, append(slices.Clone(old), text...), info.Mode()); err != nil {
		return err
	}
	if _, err := config.Load(file); err != nil {
		return errors.Join(err, os.WriteFile(file, old, info.Mode()))
	}
	return nil
}
