package main

import (
	"context"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var startupName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

type startupJob struct {
	label, file, mesh, workdir, data string
	args                             []string
}

func runStartup(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: mesh startup install|status|remove -name NAME [-- portal [options]]")
	}
	action := args[0]
	if action != "install" && action != "remove" && action != "status" {
		return errors.New("choose startup install, status, or remove")
	}
	flags := flag.NewFlagSet("startup "+action, flag.ContinueOnError)
	name := flags.String("name", "portal", "local background job name")
	workdir := flags.String("workdir", ".", "working directory for the installed Mesh job")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if !startupName.MatchString(*name) || (action != "install" && flags.NArg() != 0) {
		return errors.New("provide a valid local startup name")
	}
	root, err := meshDataRoot()
	if err != nil {
		return err
	}
	job, err := newStartupJob(*name, root)
	if err != nil {
		return err
	}
	switch action {
	case "status":
		return job.status()
	case "remove":
		return job.remove()
	}
	job.args = flags.Args()
	if len(job.args) == 0 {
		job.args = []string{"portal"}
	}
	if job.args[0] != "portal" && job.args[0] != "worker" && !strings.HasPrefix(job.args[0], "-") {
		return errors.New("startup jobs can run the portal, a worker, or a static requester")
	}
	job.mesh, err = os.Executable()
	if err != nil {
		return err
	}
	job.mesh, err = filepath.EvalSymlinks(job.mesh)
	if err != nil {
		return err
	}
	job.workdir, err = filepath.Abs(*workdir)
	if err != nil {
		return err
	}
	if !persistentStartupPath(job.mesh) || !persistentStartupPath(job.workdir) || !persistentStartupPath(job.data) {
		return errors.New("install Mesh and its working directory outside temporary storage before enabling login startup")
	}
	return job.install()
}

func persistentStartupPath(path string) bool {
	path = canonicalStartupPath(path)
	for _, temporary := range []string{os.TempDir(), "/tmp", "/private/tmp", "/var/tmp", "/private/var/tmp"} {
		relative, err := filepath.Rel(canonicalStartupPath(temporary), path)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return false
		}
	}
	return filepath.IsAbs(path)
}

func canonicalStartupPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

func newStartupJob(name, root string) (startupJob, error) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		return startupJob{}, err
	}
	job := startupJob{label: "org.ai-inference-mesh.startup." + name, data: filepath.Join(root, "startup", name)}
	switch runtime.GOOS {
	case "darwin":
		job.file = filepath.Join(userHome, "Library", "LaunchAgents", job.label+".plist")
	case "linux":
		config, err := os.UserConfigDir()
		if err != nil {
			return startupJob{}, err
		}
		job.file = filepath.Join(config, "systemd", "user", job.label+".service")
	case "windows":
		job.file = filepath.Join(job.data, "job.xml")
	default:
		return startupJob{}, errors.New("Mesh login startup is available on macOS, Linux with systemd, and Windows")
	}
	return job, nil
}

func (j startupJob) install() error {
	if err := os.MkdirAll(j.data, 0700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(j.file), 0700); err != nil {
		return err
	}
	definition, err := j.definition()
	if err != nil {
		return err
	}
	file, err := os.OpenFile(j.file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return errors.New("this startup job is already configured; remove it before changing its arguments")
		}
		return err
	}
	_, written := file.Write(definition)
	if err := errors.Join(written, file.Close()); err != nil {
		_ = os.Remove(j.file)
		return err
	}
	if err := j.register(); err != nil {
		_ = os.Remove(j.file)
		return err
	}
	fmt.Printf("Installed Mesh login startup job %s\n", j.label)
	return nil
}

func (j startupJob) register() error {
	switch runtime.GOOS {
	case "darwin":
		_, err := startupCommand("/bin/launchctl", "bootstrap", j.macDomain(), j.file)
		return err
	case "linux":
		if _, err := startupCommand("/usr/bin/systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		unit := filepath.Base(j.file)
		_, err := startupCommand("/usr/bin/systemctl", "--user", "enable", "--now", unit)
		if err != nil {
			_, _ = startupCommand("/usr/bin/systemctl", "--user", "disable", "--now", unit)
		}
		return err
	default:
		task := startupWindowsTool()
		if _, err := startupCommand(task, "/Create", "/TN", j.label, "/XML", j.file); err != nil {
			return err
		}
		_, err := startupCommand(task, "/Run", "/TN", j.label)
		if err != nil {
			_, _ = startupCommand(task, "/Delete", "/TN", j.label, "/F")
		}
		return err
	}
}

func (j startupJob) status() error {
	if _, err := os.Stat(j.file); err != nil {
		return err
	}
	var status string
	var err error
	switch runtime.GOOS {
	case "darwin":
		status, err = startupCommand("/bin/launchctl", "print", j.macDomain()+"/"+j.label)
	case "linux":
		status, err = startupCommand("/usr/bin/systemctl", "--user", "is-active", filepath.Base(j.file))
	default:
		status, err = startupCommand(startupWindowsTool(), "/Query", "/TN", j.label, "/FO", "LIST")
	}
	if status != "" {
		fmt.Println(status)
	}
	return err
}

func (j startupJob) remove() error {
	if _, err := os.Stat(j.file); err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		target := j.macDomain() + "/" + j.label
		if _, err := startupCommand("/bin/launchctl", "print", target); err == nil {
			if _, err := startupCommand("/bin/launchctl", "bootout", target); err != nil {
				return err
			}
		}
	case "linux":
		if _, err := startupCommand("/usr/bin/systemctl", "--user", "disable", "--now", filepath.Base(j.file)); err != nil {
			return err
		}
	default:
		task := startupWindowsTool()
		_, _ = startupCommand(task, "/End", "/TN", j.label)
		if _, err := startupCommand(task, "/Delete", "/TN", j.label, "/F"); err != nil {
			return err
		}
	}
	if err := os.Remove(j.file); err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		_, err := startupCommand("/usr/bin/systemctl", "--user", "daemon-reload")
		return err
	}
	return nil
}

func (j startupJob) macDomain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

func startupCommand(binary string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
	text := strings.TrimSpace(string(output))
	if err != nil {
		return text, fmt.Errorf("%s: %w: %s", filepath.Base(binary), err, text)
	}
	return text, nil
}

func startupXML(value string) string {
	var escaped strings.Builder
	_ = xml.EscapeText(&escaped, []byte(value))
	return escaped.String()
}
