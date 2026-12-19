package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type gpuFanStatus struct {
	Detected      bool     `json:"detected"`
	Device        string   `json:"device"`
	PCIAddress    string   `json:"pci_address"`
	TemperatureC  *float64 `json:"temperature_c,omitempty"`
	FanRPM        *int     `json:"fan_rpm,omitempty"`
	PWMPercent    *int     `json:"pwm_percent,omitempty"`
	Control       string   `json:"control"`
	TargetRunning bool     `json:"target_running"`
	Message       string   `json:"message,omitempty"`
}

type gasketFanController struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	done   chan error
	target int
}

var gasketFan = &gasketFanController{}

func detectRX570Hwmon() (string, string, error) {
	devices, err := filepath.Glob("/sys/bus/pci/devices/*")
	if err != nil {
		return "", "", err
	}
	found := []string{}
	for _, device := range devices {
		vendor, _ := os.ReadFile(filepath.Join(device, "vendor"))
		product, _ := os.ReadFile(filepath.Join(device, "device"))
		if strings.TrimSpace(string(vendor)) == "0x1002" && strings.TrimSpace(string(product)) == "0x67df" {
			found = append(found, device)
		}
	}
	if len(found) != 1 {
		return "", "", fmt.Errorf("expected one RX 570 (AMD 1002:67df), found %d", len(found))
	}
	hwmon, _ := filepath.Glob(filepath.Join(found[0], "hwmon", "hwmon*"))
	for _, dir := range hwmon {
		for _, name := range []string{"temp1_input", "pwm1", "pwm1_enable"} {
			if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
				goto next
			}
		}
		return dir, filepath.Base(found[0]), nil
	next:
	}
	return "", filepath.Base(found[0]), errors.New("RX 570 fan-control sysfs attributes are unavailable")
}

func readFanInt(dir, name string) (int, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

func currentGPUFanStatus() gpuFanStatus {
	st := gpuFanStatus{Control: "unknown"}
	dir, pci, err := detectRX570Hwmon()
	if err != nil {
		st.Message = err.Error()
		return st
	}
	st.Detected, st.Device, st.PCIAddress = true, "AMD Radeon RX 570", pci
	if milli, err := readFanInt(dir, "temp1_input"); err == nil {
		value := float64(milli) / 1000
		st.TemperatureC = &value
	}
	if rpm, err := readFanInt(dir, "fan1_input"); err == nil {
		st.FanRPM = &rpm
	}
	pwm, pwmErr := readFanInt(dir, "pwm1")
	max, maxErr := readFanInt(dir, "pwm1_max")
	if pwmErr == nil && maxErr == nil && max > 0 {
		pct := pwm * 100 / max
		st.PWMPercent = &pct
	}
	if mode, err := readFanInt(dir, "pwm1_enable"); err == nil {
		switch mode {
		case 2:
			st.Control = "automatic"
		case 1:
			st.Control = "manual"
		default:
			st.Control = fmt.Sprintf("kernel mode %d", mode)
		}
	}
	return st
}

func (c *gasketFanController) status() gpuFanStatus {
	st := currentGPUFanStatus()
	c.mu.Lock()
	cmd, target := c.cmd, c.target
	c.mu.Unlock()
	if cmd != nil && cmd.Process != nil && cmd.Process.Signal(nil) == nil {
		st.TargetRunning = true
		st.Control = "temperature target"
		st.Message = fmt.Sprintf("Holding near %d °C; Stop or choose a preset to end target control.", target)
	}
	return st
}

func (c *gasketFanController) Control(mode string, pwm, target int) error {
	switch mode {
	case "automatic":
		if err := c.StopTarget(); err != nil {
			return err
		}
		return runFanScript("--auto")
	case "quiet", "workload", "max":
		if err := c.StopTarget(); err != nil {
			return err
		}
		return runFanScript("--preset=" + mode)
	case "custom":
		if pwm < 35 || pwm > 100 {
			return errors.New("custom fan speed must be between 35% and 100%")
		}
		if err := c.StopTarget(); err != nil {
			return err
		}
		raw := (pwm*255 + 50) / 100
		if raw < 90 {
			raw = 90
		}
		return runFanScript(fmt.Sprintf("--pwm=%d", raw))
	case "target":
		if target < 50 || target > 75 {
			return errors.New("temperature target must be between 50 °C and 75 °C")
		}
		return c.StartTarget(target)
	default:
		return errors.New("choose automatic, quiet, workload, max, custom, or target")
	}
}

func fanScriptPath() (string, error) {
	seeds := []string{}
	if exe, err := os.Executable(); err == nil {
		seeds = append(seeds, filepath.Dir(exe))
	}
	if cwd, err := os.Getwd(); err == nil {
		seeds = append(seeds, cwd)
	}
	seen := map[string]bool{}
	for _, seed := range seeds {
		current, err := filepath.Abs(seed)
		if err != nil {
			continue
		}
		for i := 0; i < 8; i++ {
			if seen[current] {
				break
			}
			seen[current] = true
			candidate := filepath.Join(current, "set_gpu_fan.sh")
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return candidate, nil
			}
			parent := filepath.Dir(current)
			if parent == current {
				break
			}
			current = parent
		}
	}
	return "", errors.New("set_gpu_fan.sh was not found beside the Gasket installation")
}

func fanEnvironment() []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "GASKET_FAN_NONINTERACTIVE=") {
			env = append(env, item)
		}
	}
	return append(env, "GASKET_FAN_NONINTERACTIVE=1")
}

func checkFanSudo() error {
	cmd := exec.Command("sudo", "-n", "-v")
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("fan control needs administrator authorization; authenticate with sudo in a terminal, then retry (%s)", msg)
	}
	return nil
}

func runFanScript(args ...string) error {
	script, err := fanScriptPath()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sudo", append([]string{"-n", "--", script}, args...)...)
	cmd.Env = fanEnvironment()
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(strings.ToLower(msg), "password is required") || strings.Contains(strings.ToLower(msg), "a password is required") {
			return errors.New("fan control needs administrator authorization; authenticate with sudo in a terminal, then try again")
		}
		if msg != "" {
			return fmt.Errorf("fan command failed: %s", msg)
		}
		return fmt.Errorf("fan command failed: %w", err)
	}
	return nil
}

func (c *gasketFanController) StartTarget(target int) error {
	if target < 50 || target > 75 {
		return errors.New("temperature target must be between 50 °C and 75 °C")
	}
	if !currentGPUFanStatus().Detected {
		return errors.New("RX 570 fan controls are unavailable")
	}
	if err := checkFanSudo(); err != nil {
		return err
	}
	c.mu.Lock()
	if c.cmd != nil {
		c.mu.Unlock()
		return errors.New("temperature target control is already running")
	}
	c.mu.Unlock()
	script, err := fanScriptPath()
	if err != nil {
		return err
	}
	cmd := exec.Command("sudo", "-n", "--", script, fmt.Sprintf("--target-c=%d", target))
	cmd.Env = fanEnvironment()
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	c.mu.Lock()
	if c.cmd != nil {
		c.mu.Unlock()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		_ = cmd.Wait()
		return errors.New("temperature target control is already running")
	}
	c.cmd, c.done, c.target = cmd, done, target
	c.mu.Unlock()
	go func() {
		err := cmd.Wait()
		done <- err
		c.mu.Lock()
		if c.cmd == cmd {
			c.cmd, c.done, c.target = nil, nil, 0
		}
		c.mu.Unlock()
	}()
	// Fail quickly if sudo authorization or the hardware check rejected startup.
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("target fan control failed to start; check sudo authorization and fan logs: %w", err)
		}
		return errors.New("target fan control exited during startup")
	case <-time.After(200 * time.Millisecond):
		return nil
	}
}

func (c *gasketFanController) StopTarget() error {
	c.mu.Lock()
	cmd, done := c.cmd, c.done
	c.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-done:
		return nil
	case <-time.After(6 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		select {
		case <-done:
			return errors.New("fan target helper did not stop cleanly; verify automatic control in the UI")
		case <-time.After(time.Second):
			return errors.New("fan target helper could not be stopped")
		}
	}
}

func (c *gasketFanController) Close() error { return c.StopTarget() }

func (h *Handler) fanStatus(w http.ResponseWriter, r *http.Request) {
	wire(w, http.StatusOK, gasketFan.status())
}

func (h *Handler) fanControl(w http.ResponseWriter, r *http.Request) {
	if !requireLocalBrowserOrigin(w, r) {
		return
	}
	var req struct {
		Mode   string `json:"mode"`
		PWM    int    `json:"pwm"`
		Target int    `json:"target_c"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil {
		errJSON(w, http.StatusBadRequest, "invalid fan control request")
		return
	}
	if !currentGPUFanStatus().Detected {
		errJSON(w, http.StatusUnprocessableEntity, "RX 570 fan controls are unavailable")
		return
	}
	if err := gasketFan.Control(req.Mode, req.PWM, req.Target); err != nil {
		errJSON(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	wire(w, http.StatusOK, gasketFan.status())
}
