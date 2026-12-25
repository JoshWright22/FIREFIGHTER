package main

import (
	"fmt"
	"os/exec"
	"runtime"

	"github.com/JoshWright22/firefighter/internal/client"
)

// viewCmd opens the guard's live view page in the default browser (or prints its address).
func viewCmd(args []string) error {
	print := false
	for _, a := range args {
		switch a {
		case "--print", "-p":
			print = true
		default:
			return fmt.Errorf("usage: firefighter view [--print]")
		}
	}
	c, err := client.Connect()
	if err != nil {
		return err
	}
	u := c.ViewURL()
	if print {
		fmt.Println(u)
		return nil
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	if err := cmd.Start(); err != nil {
		fmt.Println(u)
		return fmt.Errorf("couldn't open a browser (%v); open the address above", err)
	}
	fmt.Println("opened", u)
	fmt.Println("(the page is local and read-only; after the guard restarts, run firefighter view again)")
	return nil
}
