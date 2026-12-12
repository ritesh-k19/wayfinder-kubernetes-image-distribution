package fixture

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestBuildExecutableIsDeterministic(t *testing.T) {
	first, err := buildExecutable()
	if err != nil {
		t.Fatalf("buildExecutable() error = %v", err)
	}
	second, err := buildExecutable()
	if err != nil {
		t.Fatalf("buildExecutable() (second) error = %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("buildExecutable() is not byte-for-byte reproducible")
	}
	if len(first) == 0 {
		t.Fatal("buildExecutable() returned nothing")
	}
}

// TestBuildExecutableIsAWellFormedELF checks the header and the single program
// header field by field. These are the fields the kernel uses to map the image;
// a mistake in any of them makes the binary unloadable rather than merely wrong.
func TestBuildExecutableIsAWellFormedELF(t *testing.T) {
	image, err := buildExecutable()
	if err != nil {
		t.Fatalf("buildExecutable() error = %v", err)
	}
	le := binary.LittleEndian

	if !bytes.Equal(image[0:4], []byte{0x7f, 'E', 'L', 'F'}) {
		t.Fatalf("bad magic: % x", image[0:4])
	}
	if image[4] != elfClass64 {
		t.Errorf("EI_CLASS = %d, want %d (ELFCLASS64)", image[4], elfClass64)
	}
	if image[5] != elfData2LSB {
		t.Errorf("EI_DATA = %d, want %d (ELFDATA2LSB)", image[5], elfData2LSB)
	}
	if image[6] != elfVersion1 {
		t.Errorf("EI_VERSION = %d, want %d", image[6], elfVersion1)
	}
	if image[7] != elfOSABINone {
		t.Errorf("EI_OSABI = %d, want %d", image[7], elfOSABINone)
	}
	// e_ident padding must stay zero; a stray byte here is silently ignored by
	// some loaders and rejected by others.
	for i := 8; i < 16; i++ {
		if image[i] != 0 {
			t.Errorf("e_ident[%d] = %#x, want 0", i, image[i])
		}
	}

	if got := le.Uint16(image[16:]); got != elfTypeExec {
		t.Errorf("e_type = %d, want %d (ET_EXEC)", got, elfTypeExec)
	}
	if got := le.Uint16(image[18:]); got != elfMachineX86 {
		t.Errorf("e_machine = %d, want %d (EM_X86_64)", got, elfMachineX86)
	}
	if got := le.Uint32(image[20:]); got != elfVersion1 {
		t.Errorf("e_version = %d, want %d", got, elfVersion1)
	}
	// The entry point must land on the code, inside the mapped segment.
	entry := le.Uint64(image[24:])
	want := uint64(loadBase + codeOffset)
	if entry != want {
		t.Errorf("e_entry = %#x, want %#x", entry, want)
	}
	if entry < loadBase || entry >= loadBase+uint64(len(image)) {
		t.Errorf("e_entry %#x is outside the mapped image [%#x, %#x)",
			entry, loadBase, loadBase+uint64(len(image)))
	}

	if got := le.Uint64(image[32:]); got != elfHeaderSize {
		t.Errorf("e_phoff = %d, want %d", got, elfHeaderSize)
	}
	if got := le.Uint16(image[52:]); got != elfHeaderSize {
		t.Errorf("e_ehsize = %d, want %d", got, elfHeaderSize)
	}
	if got := le.Uint16(image[54:]); got != programHdrSize {
		t.Errorf("e_phentsize = %d, want %d", got, programHdrSize)
	}
	if got := le.Uint16(image[56:]); got != 1 {
		t.Errorf("e_phnum = %d, want 1", got)
	}

	// The program header must describe one loadable, executable segment that
	// covers the whole file, because the code and the greeting are both needed.
	header := image[elfHeaderSize:]
	if got := le.Uint32(header[0:]); got != ptLoad {
		t.Errorf("p_type = %d, want %d (PT_LOAD)", got, ptLoad)
	}
	if got := le.Uint32(header[4:]); got != pfReadExec {
		t.Errorf("p_flags = %d, want %d (R|X)", got, pfReadExec)
	}
	if got := le.Uint64(header[8:]); got != 0 {
		t.Errorf("p_offset = %d, want 0", got)
	}
	if got := le.Uint64(header[16:]); got != loadBase {
		t.Errorf("p_vaddr = %#x, want %#x", got, loadBase)
	}
	if got := le.Uint64(header[24:]); got != loadBase {
		t.Errorf("p_paddr = %#x, want %#x", got, loadBase)
	}
	if got := le.Uint64(header[32:]); got != uint64(len(image)) {
		t.Errorf("p_filesz = %d, want %d (whole file)", got, len(image))
	}
	if got := le.Uint64(header[40:]); got != uint64(len(image)) {
		t.Errorf("p_memsz = %d, want %d", got, len(image))
	}
	align := le.Uint64(header[48:])
	offset := le.Uint64(header[8:])
	vaddr := le.Uint64(header[16:])
	if align == 0 {
		t.Error("p_align is 0, which is only legal for PT_GNU_STACK-like segments")
	}
	if offset%align != vaddr%align {
		t.Errorf("p_offset (%d) and p_vaddr (%#x) must be congruent modulo p_align (%d)",
			offset, vaddr, align)
	}
}

// TestBuildExecutableCodeTargetsTheGreeting disassembles the handful of
// immediates the program depends on. If the code is edited without updating the
// constants, this fails instead of producing a binary that segfaults at runtime.
func TestBuildExecutableCodeTargetsTheGreeting(t *testing.T) {
	image, err := buildExecutable()
	if err != nil {
		t.Fatalf("buildExecutable() error = %v", err)
	}
	le := binary.LittleEndian
	code := image[codeOffset : codeOffset+codeSize]

	if len(code) != codeSize {
		t.Fatalf("code is %d bytes, want %d", len(code), codeSize)
	}

	// mov rax, SYS_write  and  mov rdi, STDOUT_FILENO
	if got := le.Uint32(code[3:]); got != sysWrite {
		t.Errorf("first syscall number = %d, want %d (SYS_write)", got, sysWrite)
	}
	if got := le.Uint32(code[10:]); got != stdout {
		t.Errorf("first file descriptor = %d, want %d (stdout)", got, stdout)
	}

	// lea rsi, [rip + disp32]: the target must be the greeting, inside the file.
	displacement := int32(le.Uint32(code[leaDisplacementOffset:]))
	rip := codeOffset + 14 + 7
	target := rip + int(displacement)
	if target != messageOffset {
		t.Errorf("lea targets offset %d, want %d", target, messageOffset)
	}
	if target < 0 || target >= len(image) {
		t.Fatalf("lea targets offset %d, which is outside the %d byte image", target, len(image))
	}
	if got := string(image[target : target+len(Greeting)]); got != Greeting {
		t.Errorf("lea does not point at the greeting: got %q", got)
	}

	// mov edx, message length
	if got := le.Uint32(code[messageLengthOffset:]); got != uint32(len(Greeting)) {
		t.Errorf("message length immediate = %d, want %d", got, len(Greeting))
	}

	// The two syscall instructions and the exit setup.
	if !bytes.Equal(code[26:28], []byte{0x0f, 0x05}) {
		t.Errorf("expected the write syscall at code[26:28], got % x", code[26:28])
	}
	if !bytes.Equal(code[38:40], []byte{0x0f, 0x05}) {
		t.Errorf("expected the exit syscall at code[38:40], got % x", code[38:40])
	}
	if got := le.Uint32(code[31:]); got != sysExit {
		t.Errorf("second syscall number = %d, want %d (SYS_exit)", got, sysExit)
	}
}

// TestBuildExecutableRuns is the real check: it puts the payload on disk and
// executes it, which is exactly what runc does. It only runs where the host can
// execute a linux/amd64 binary, so on other platforms it is skipped rather than
// silently passing.
func TestBuildExecutableRuns(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skipf("payload is linux/amd64; this host is %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	image, err := buildExecutable()
	if err != nil {
		t.Fatalf("buildExecutable() error = %v", err)
	}

	path := filepath.Join(t.TempDir(), ExecutablePath)
	if err := os.WriteFile(path, image, 0o755); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	var stdout, stderr bytes.Buffer
	command := exec.Command(path)
	command.Stdout = &stdout
	command.Stderr = &stderr

	err = command.Run()
	if err != nil {
		t.Fatalf("executing the payload failed: %v (stderr: %q)", err, stderr.String())
	}
	if got := stdout.String(); got != Greeting {
		t.Fatalf("payload printed %q, want %q", got, Greeting)
	}
	if stderr.Len() != 0 {
		t.Fatalf("payload wrote to stderr: %q", stderr.String())
	}
}
