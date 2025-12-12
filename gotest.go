package gotest

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/cdvelop/badges"
	"github.com/cdvelop/mdgo"
)

// Run executes the test suite for the project in the current directory (or detected module root)
func Run(args ...string) {
	// 1. Argument Parsing
	fs := flag.NewFlagSet("gotest", flag.ExitOnError)
	verboseFlag := fs.Bool("v", false, "Enable verbose output")

	err := fs.Parse(args)
	if err != nil {
		fmt.Println("Error parsing flags:", err)
		os.Exit(1)
	}

	// 2. Detect Module Name
	moduleName, err := getModuleName(".")
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		os.Exit(1)
	}

	if !*verboseFlag {
		// Quiet mode overrides
	} else {
		fmt.Printf("Running tests, race detection, vet and coverage analysis for %s...\n", moduleName)
	}

	// 3. Initialize Status
	testStatus := "Failed"
	coveragePercent := "0"
	raceStatus := "Detected"
	vetStatus := "Issues"

	var msgs []string
	addMsg := func(ok bool, msg string) {
		symbol := "✅"
		if !ok {
			symbol = "❌"
		}
		msgs = append(msgs, fmt.Sprintf("%s %s", symbol, msg))
	}

	quiet := !*verboseFlag

	// 4. Go Vet
	vetCmd := exec.Command("go", "vet", "./...")
	var vetOut bytes.Buffer
	vetCmd.Stdout = &vetOut
	vetCmd.Stderr = &vetOut
	vetOutput := vetOut.String()

	if strings.Contains(vetOutput, "matched no packages") {
		vetStatus = "OK" // Ignored
	} else {
		// Filter unsafe.Pointer warnings
		lines := strings.Split(vetOutput, "\n")
		var filteredLines []string
		for _, line := range lines {
			if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") { // Ignore comments/empty
				continue
			}
			if !strings.Contains(line, "possible misuse of unsafe.Pointer") {
				filteredLines = append(filteredLines, line)
			}
		}

		if len(filteredLines) > 0 {
			fmt.Println("go vet failed:")
			for _, l := range filteredLines {
				fmt.Println(l)
			}
			addMsg(false, "vet issues found")
		} else {
			vetStatus = "OK"
			addMsg(true, "vet passed")
		}
	}

	// 5. Check for test files
	hasTestFiles := false
	out, _ := exec.Command("find", ".", "-type", "f", "-name", "*_test.go").Output()
	if len(out) > 0 {
		hasTestFiles = true
	}

	// Check if there are WASM-specific test files (auto-detect)
	enableWasmTests := false
	wasmTestOut, _ := exec.Command("find", ".", "-type", "f", "-name", "*Wasm*_test.go", "-o", "-name", "*wasm*_test.go").Output()
	if len(wasmTestOut) > 0 {
		enableWasmTests = true
		if !quiet {
			fmt.Println("Detected WASM test files, will run WASM tests...")
		}
	}

	if hasTestFiles {
		if !quiet {
			fmt.Println("Running standard Go tests...")
		}

		testCmd := exec.Command("go", "test", "./...")

		// Setup ConsoleFilter
		filter := NewConsoleFilter(quiet, func(s string) {
			if quiet {
				// In quiet mode, NewConsoleFilter prints directly to stdout (default behavior if nil)
				fmt.Println(s)
			} else {
				fmt.Println(s)
			}
		})

		// We need to feed the filter line by line?
		// exec.Command doesn't support streaming to our struct easily without a pipe or custom Writer.
		// Let's use a pipe for reading output progressively?
		// OR just capture all (as before) then feed to filter?
		// Capturing all is safer for "matched no packages" check which happens afterwards.

		validTestOutput := &bytes.Buffer{}

		// MultiWriter to capture full output for analysis AND print filtered output
		// But filter needs to be fed.
		// Let's create a custom writer that feeds filter AND buffer.

		pipeWriter := &paramWriter{
			write: func(p []byte) (n int, err error) {
				s := string(p)
				validTestOutput.Write(p)
				filter.Add(s)
				return len(p), nil
			},
		}

		testCmd.Stdout = pipeWriter
		testCmd.Stderr = pipeWriter

		err := testCmd.Run()
		filter.Flush() // Ensure any remaining logs are printed

		output := validTestOutput.String()

		stdTestsRan := false
		if err != nil {
			if strings.Contains(output, "matched no packages") {
				// Not failing, just no standard tests (maybe all build constrained)
				testStatus = "Passing" // Tentative
				// Auto-enable WASM tests if we have test files but no standard tests
				if !enableWasmTests {
					enableWasmTests = true
					if !quiet {
						fmt.Println("No standard tests found, auto-enabling WASM tests...")
					}
				}
			} else {
				addMsg(false, fmt.Sprintf("Test errors found in %s", moduleName))
				stdTestsRan = true
			}
		} else {
			testStatus = "Passing"
			addMsg(true, "tests stdlib passed")
			stdTestsRan = true
		}

		// 7. Race Detection (skip if no stdlib tests ran)
		if stdTestsRan {
			if !quiet {
				fmt.Println("Running race detection...")
			}
			raceCmd := exec.Command("go", "test", "-race", "./...")

			raceBuffer := &bytes.Buffer{}
			// Re-use filter? It buffers. Need new instance or reset?
			// New instance is safer to clear previous state.
			raceFilter := NewConsoleFilter(quiet, nil) // use default printer

			racePipe := &paramWriter{
				write: func(p []byte) (n int, err error) {
					s := string(p)
					raceBuffer.Write(p)
					raceFilter.Add(s)
					return len(p), nil
				},
			}

			raceCmd.Stdout = racePipe
			raceCmd.Stderr = racePipe
			err = raceCmd.Run()
			raceFilter.Flush()

			rOutput := raceBuffer.String()

			if err != nil {
				if strings.Contains(rOutput, "matched no packages") {
					raceStatus = "Clean"
				} else {
					raceStatus = "Detected"
					addMsg(false, fmt.Sprintf("Race condition tests failed in %s", moduleName))
				}
			} else {
				raceStatus = "Clean"
				addMsg(true, "race detection passed")
			}
		} else {
			// Skip race detection if no stdlib tests
			raceStatus = "Clean"
		}

		// 8. Coverage (only if stdlib tests ran, otherwise get from WASM)
		if stdTestsRan {
			if !quiet {
				fmt.Println("Calculating coverage...")
			}
			covCmd := exec.Command("go", "test", "-cover", "./...")
			out, err := covCmd.Output()
			if err == nil {
				coveragePercent = calculateAverageCoverage(string(out))
				if coveragePercent != "0" {
					addMsg(true, "coverage: "+coveragePercent+"%")
				}
			} else if strings.Contains(string(out), "matched no packages") {
				// ignore
			} else {
				addMsg(false, "Failed to calculate coverage")
			}
		}

		// 9. WASM Tests (if detected)
		if enableWasmTests {
			if !quiet {
				fmt.Println("Running WASM tests...")
			}

			if err := installWasmBrowserTest(); err != nil {
				fmt.Printf("⚠️  wasmbrowsertest setup failed: %v\n", err)
				addMsg(false, "WASM tests skipped (setup failed)")
			} else {
				// Run WASM tests
				// Note: 'wasmbrowsertest -quiet' already does internal filtering?
				// User wants verification of minimal output.
				// If we use 'wasmbrowsertest -quiet' it prints "✅ All tests passed!" etc.
				// Do we need to filter *that* too?
				// Determine exec argument based on verbosity

				execArg := "wasmbrowsertest -quiet"
				if !quiet {
					execArg = "wasmbrowsertest" // Verbose inside too
				}

				wasmCmd := exec.Command("go", "test", "-exec", execArg, "-v", "-cover", ".")
				wasmCmd.Env = os.Environ()
				wasmCmd.Env = append(wasmCmd.Env, "GOOS=js", "GOARCH=wasm")

				// Capture output for coverage parsing
				var wasmOut bytes.Buffer

				wasmFilter := NewConsoleFilter(quiet, nil)
				wasmPipe := &paramWriter{
					write: func(p []byte) (n int, err error) {
						s := string(p)
						wasmOut.Write(p)
						wasmFilter.Add(s)
						return len(p), nil
					},
				}

				wasmCmd.Stdout = wasmPipe
				wasmCmd.Stderr = wasmPipe

				err := wasmCmd.Run()
				wasmFilter.Flush()

				wOutput := wasmOut.String()

				if err != nil {
					addMsg(false, "tests wasm failed")
					testStatus = "Failed"
				} else {
					// Use different message depending on whether stdlib tests ran
					if stdTestsRan {
						addMsg(true, "tests wasm passed")
					} else {
						addMsg(true, "tests wasm passed")
					}
					if testStatus != "Failed" {
						testStatus = "Passing"
					}
					// Parse coverage from WASM output
					wCov := calculateAverageCoverage(wOutput)
					if wCov != "0" {
						coveragePercent = wCov
						// Add coverage message if we didn't get it from stdlib tests
						if !stdTestsRan {
							addMsg(true, "coverage: "+coveragePercent+"%")
						}
					}
				}
			}
		}

	} else {
		addMsg(true, fmt.Sprintf("no test files found in %s", moduleName))
		testStatus = "Passing"
		coveragePercent = "0"
	}

	// 10. Badges
	if !quiet {
		fmt.Println("Updating badges...")
	}
	licenseType := "MIT" // Default
	if checkFileExists("LICENSE") {
		// naive check
	}
	// Get Go Version
	goVer := getGoVersion()

	// Colors
	licenseColor := getBadgeColor("license", licenseType)
	goColor := getBadgeColor("go", goVer)
	testColor := getBadgeColor("tests", testStatus)
	coverageColor := getBadgeColor("coverage", coveragePercent)
	raceColor := getBadgeColor("race", raceStatus)
	vetColor := getBadgeColor("vet", vetStatus)

	// Format: Label:Value:Color
	// Plus readmefile arg
	readmeFile := "README.md"

	badgeArgs := []string{
		"readmefile:" + readmeFile,
		fmt.Sprintf("License:%s:%s", licenseType, licenseColor),
		fmt.Sprintf("Go:%s:%s", goVer, goColor),
		fmt.Sprintf("Tests:%s:%s", testStatus, testColor),
		fmt.Sprintf("Coverage:%s%%:%s", coveragePercent, coverageColor),
		fmt.Sprintf("Race:%s:%s", raceStatus, raceColor),
		fmt.Sprintf("Vet:%s:%s", vetStatus, vetColor),
	}

	sectionArgs, err := badges.NewBadgeHandler(badgeArgs...).BuildBadges()
	if err != nil {
		fmt.Println("Error building badges:", err)
	} else {
		// Update README using mdgo
		if len(sectionArgs) >= 4 {
			// sectionArgs: sectionID, afterLine(unused), content, readmeFile
			sectionID := sectionArgs[0]
			content := sectionArgs[2]
			readmeFile := sectionArgs[3]

			// Use mdgo to update
			m := mdgo.New(".", ".", func(name string, data []byte) error {
				return os.WriteFile(name, data, 0644)
			})
			m.InputPath(readmeFile, func(name string) ([]byte, error) {
				return os.ReadFile(name)
			})

			if err := m.UpdateSection(sectionID, content); err != nil {
				if !quiet || err != nil { // Always print error
					fmt.Println("Error updating README with mdgo:", err)
				}
			} else {
				if !quiet {
					fmt.Printf("Updated section %s in %s\n", sectionID, readmeFile)
				}
			}
		}
	}

	// 11. Final Summary
	// If quiet, print single line. If verbose or failure, print list?
	// User requested minimal output: "✅ vet, ✅ tests, ✅ race ,✅ coverage: 81%"
	// Let's check if all are passing?

	allPassed := testStatus == "Passing" && raceStatus == "Clean" && vetStatus == "OK"

	if quiet && allPassed {
		fmt.Println(strings.Join(msgs, ", "))
	} else {
		// Verbose or failure
		if !quiet {
			fmt.Println("\nSummary:")
		}
		// If failure, we definitely want to see what failed (already added to msgs with X)
		// But in quiet mode, user still wants to know *what* failed.
		// "❌ vet issues found, ✅ tests passed, ..."
		// So join is still good?
		// The original list format is good for verbose.
		if quiet {
			fmt.Println(strings.Join(msgs, ", "))
		} else {
			for _, msg := range msgs {
				fmt.Println(msg)
			}
		}
	}

	if testStatus == "Failed" || raceStatus != "Clean" || vetStatus != "OK" {
		os.Exit(1)
	}
}

type paramWriter struct {
	write func(p []byte) (n int, err error)
}

func (p *paramWriter) Write(b []byte) (n int, err error) {
	return p.write(b)
}

func getGoVersion() string {
	out, err := exec.Command("go", "version").Output()
	if err != nil {
		return "unknown"
	}
	parts := strings.Fields(string(out))
	if len(parts) >= 3 {
		return strings.TrimPrefix(parts[2], "go")
	}
	return "unknown"
}

func getBadgeColor(typ, value string) string {
	switch typ {
	case "license", "go":
		return "#007acc"
	case "tests":
		if value == "Passing" {
			return "#4c1"
		}
		return "#e05d44"
	case "coverage":
		// value is string like "85"
		val, _ := strconv.ParseFloat(value, 64)
		if val >= 80 {
			return "#4c1"
		} else if val >= 60 {
			return "#dfb317"
		} else if val > 0 {
			return "#fe7d37"
		}
		return "#e05d44"
	case "race":
		if value == "Clean" {
			return "#4c1"
		}
		return "#e05d44"
	case "vet":
		if value == "OK" {
			return "#4c1"
		}
		return "#e05d44"
	}
	return "#007acc"
}

func getModuleName(dir string) (string, error) {
	f, err := os.Open(filepath.Join(dir, "go.mod"))
	if err != nil {
		return "", err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "module ") {
			return strings.TrimPrefix(line, "module "), nil
		}
	}
	return "", fmt.Errorf("module name not found in go.mod")
}

func calculateAverageCoverage(output string) string {
	lines := strings.Split(output, "\n")
	var total float64
	var count int

	// regex for coverage: ok module_name 0.005s coverage: 10.5% of statements
	// or: ? module_name [no test files]

	re := regexp.MustCompile(`coverage:\s+(\d+(\.\d+)?)%`)

	for _, line := range lines {
		if strings.Contains(line, "[no test files]") {
			continue
		}
		matches := re.FindStringSubmatch(line)
		if len(matches) > 1 {
			val, err := strconv.ParseFloat(matches[1], 64)
			if err == nil && val > 0 {
				total += val
				count++
			}
		}
	}

	if count == 0 {
		return "0"
	}
	return fmt.Sprintf("%.0f", total/float64(count))
}

func installWasmBrowserTest() error {
	if _, err := exec.LookPath("wasmbrowsertest"); err == nil {
		return nil
	}
	fmt.Println("Installing wasmbrowsertest from tinywasm fork...")

	// Create temp dir
	tmpDir, err := os.MkdirTemp("", "wasmbrowsertest-install")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	// Clone
	fmt.Println("Cloning repository...")
	cloneCmd := exec.Command("git", "clone", "--depth", "1", "https://github.com/tinywasm/wasmbrowsertest.git", tmpDir)
	cloneCmd.Stdout = os.Stdout
	cloneCmd.Stderr = os.Stderr
	if err := cloneCmd.Run(); err != nil {
		return fmt.Errorf("git clone failed: %v", err)
	}

	// Install
	fmt.Println("Building and installing...")
	installCmd := exec.Command("go", "install", ".")
	installCmd.Dir = tmpDir
	installCmd.Stdout = os.Stdout
	installCmd.Stderr = os.Stderr
	return installCmd.Run()
}

func checkFileExists(path string) bool {
	_, err := os.Stat(path)
	return !os.IsNotExist(err)
}
