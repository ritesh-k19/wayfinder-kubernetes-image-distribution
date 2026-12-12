package fixture

import (
	"encoding/binary"
	"fmt"
)

// The fixture image has to be runnable, not merely pullable: a container runtime
// resolves the image config's Cmd and execs it, so the layer has to contain a
// real executable at that path. The previous fixture declared Cmd ["/bin/sh"]
// while its layer held two text files and no binaries, so containerd fetched,
// verified and unpacked the image perfectly and then failed at exec with
// "stat /bin/sh: no such file or directory".
//
// This file supplies that executable.
//
// Why a hand-assembled ELF rather than a compiled Go helper binary:
//
//   - Determinism. A `go build`ed helper's bytes depend on the Go toolchain
//     version, so the fixture would stop being byte-for-byte reproducible across
//     toolchains. The rest of this package is written so that Build() is
//     identical on every machine and every Go version; this keeps that property
//     for the whole image.
//   - No toolchain needed at test time. internal/oci/fixture is imported by the
//     registry tests, so shelling out to `go build` would add seconds to every
//     test run plus a dependency on a writable build cache.
//   - Nothing checked in. Embedding a prebuilt helper would add roughly a
//     megabyte of Go-version-locked binary to the repository.
//   - It is small. 216 bytes instead of around 1.2 MB, which keeps the demo
//     image tiny and the pull instant.
//
// The program is linux/amd64 specific, matching the Architecture and OS the
// fixture already declares and the Kind nodes it is pulled onto. It needs no
// libc, no interpreter and no shared libraries: three raw syscalls.

const (
	// ExecutablePath is the layer-relative path of the runnable payload. The
	// image config's Cmd points at it as an absolute path.
	ExecutablePath = "wayfinder-fixture"

	// ExecutableMode is the payload's file mode. runc must be able to read and
	// execute it, so it is 0755.
	ExecutableMode = 0o755

	// Greeting is what the payload writes to stdout before exiting.
	Greeting = "wayfinder-fixture: hello from the Wayfinder OCI fixture\n"
)

// ELF64 field values used below. See the System V ABI and the ELF
// specification for the layouts being populated.
const (
	elfClass64   = 2 // EI_CLASS = ELFCLASS64
	elfData2LSB  = 1 // EI_DATA  = ELFDATA2LSB
	elfVersion1  = 1 // EI_VERSION and e_version = EV_CURRENT
	elfOSABINone = 0 // EI_OSABI  = ELFOSABI_NONE

	elfTypeExec   = 2  // e_type    = ET_EXEC
	elfMachineX86 = 62 // e_machine = EM_X86_64

	ptLoad     = 1 // p_type  = PT_LOAD
	pfReadExec = 5 // p_flags = PF_R | PF_X

	// pageSize is p_align. p_offset and p_vaddr must be congruent modulo
	// p_align, and both are zero modulo this value.
	pageSize = 0x1000
)

// linux/amd64 syscall numbers and the stdout file descriptor.
const (
	sysWrite = 1  // __NR_write
	sysExit  = 60 // __NR_exit
	stdout   = 1  // STDOUT_FILENO
)

// Layout of the generated file. The image is mapped at loadBase in one
// readable, executable segment that starts at file offset 0, so the ELF header
// and the program header are part of the mapped image too.
const (
	elfHeaderSize  = 64
	programHdrSize = 56

	// loadBase is the virtual address the segment is mapped at, the
	// conventional 0x400000 for a non-PIE static executable.
	loadBase = 0x400000

	// codeOffset is where the machine code starts, straight after the ELF
	// header and the single program header. It is also the entry point.
	codeOffset = elfHeaderSize + programHdrSize

	// codeSize is the length of the machine code. A test asserts the generated
	// code is exactly this long, because the rip-relative displacement below is
	// derived from it and would otherwise go stale if the instructions changed.
	codeSize = 40

	// messageOffset is where the greeting starts, straight after the code.
	messageOffset = codeOffset + codeSize

	// Instruction offsets inside the code, used to patch the two 32-bit
	// immediates after the instruction stream has been laid out.
	//
	//	[0:7]   mov rax, SYS_write
	//	[7:14]  mov rdi, stdout
	//	[14:21] lea rsi, [rip + disp32]   disp32 lives at [17:21]
	//	[21:26] mov edx, message length    imm32 lives at [22:26]
	//	[26:28] syscall
	//	[28:35] mov rax, SYS_exit
	//	[35:38] xor rdi, rdi
	//	[38:40] syscall
	leaDisplacementOffset = 17
	messageLengthOffset   = 22
)

// messageDisplacement is the rip-relative offset from the end of the lea
// instruction to the greeting. RIP-relative addressing is measured from the
// next instruction, so this is messageOffset minus the end of the lea.
const messageDisplacement = messageOffset - (codeOffset + 14 + 7)

// buildExecutable assembles the runnable payload: a statically linked
// linux/amd64 ELF executable that writes Greeting to stdout and exits 0.
//
// It is a pure function of its inputs, so it is reproducible everywhere.
func buildExecutable() ([]byte, error) {
	message := []byte(Greeting)
	total := messageOffset + len(message)
	if total < 0 {
		return nil, fmt.Errorf("fixture payload size overflow: %d", total)
	}
	image := make([]byte, total)

	// --- ELF header ------------------------------------------------------
	// e_ident: magic, 64-bit, little endian, current version, no OS ABI, and
	// eight zero padding bytes. writeExecutable checks that the padding is
	// still zero, because a stray byte there makes the image unloadable.
	copy(image[0:16], []byte{
		0x7f, 'E', 'L', 'F',
		elfClass64, elfData2LSB, elfVersion1, elfOSABINone,
		0, 0, 0, 0, 0, 0, 0, 0,
	})
	binary.LittleEndian.PutUint16(image[16:], elfTypeExec)         // e_type
	binary.LittleEndian.PutUint16(image[18:], elfMachineX86)       // e_machine
	binary.LittleEndian.PutUint32(image[20:], elfVersion1)         // e_version
	binary.LittleEndian.PutUint64(image[24:], loadBase+codeOffset) // e_entry
	binary.LittleEndian.PutUint64(image[32:], elfHeaderSize)       // e_phoff
	binary.LittleEndian.PutUint16(image[52:], elfHeaderSize)       // e_ehsize
	binary.LittleEndian.PutUint16(image[54:], programHdrSize)      // e_phentsize
	binary.LittleEndian.PutUint16(image[56:], 1)                   // e_phnum
	// e_shoff, e_flags, e_shentsize, e_shnum and e_shstrndx are left zero: the
	// image has no section table. That is normal for a stripped static
	// executable and the kernel never reads it.

	// --- the one program header ------------------------------------------
	header := image[elfHeaderSize:]
	binary.LittleEndian.PutUint32(header[0:], ptLoad)         // p_type
	binary.LittleEndian.PutUint32(header[4:], pfReadExec)     // p_flags
	binary.LittleEndian.PutUint64(header[8:], 0)              // p_offset
	binary.LittleEndian.PutUint64(header[16:], loadBase)      // p_vaddr
	binary.LittleEndian.PutUint64(header[24:], loadBase)      // p_paddr
	binary.LittleEndian.PutUint64(header[32:], uint64(total)) // p_filesz
	binary.LittleEndian.PutUint64(header[40:], uint64(total)) // p_memsz
	binary.LittleEndian.PutUint64(header[48:], pageSize)      // p_align

	// --- machine code ----------------------------------------------------
	// write(1, message, len(message)) followed by _exit(0), in raw syscalls.
	code := make([]byte, 0, codeSize)
	code = append(code,
		// mov rax, SYS_write
		0x48, 0xc7, 0xc0, byte(sysWrite), 0x00, 0x00, 0x00,
		// mov rdi, STDOUT_FILENO
		0x48, 0xc7, 0xc7, byte(stdout), 0x00, 0x00, 0x00,
		// lea rsi, [rip + disp32]; the displacement is patched in below.
		0x48, 0x8d, 0x35, 0x00, 0x00, 0x00, 0x00,
	)
	binary.LittleEndian.PutUint32(code[leaDisplacementOffset:], uint32(messageDisplacement))
	// mov edx, message length; the immediate is patched in below.
	code = append(code, 0xba, 0x00, 0x00, 0x00, 0x00)
	binary.LittleEndian.PutUint32(code[messageLengthOffset:], uint32(len(message)))
	code = append(code,
		0x0f, 0x05, // syscall
		// mov rax, SYS_exit
		0x48, 0xc7, 0xc0, byte(sysExit), 0x00, 0x00, 0x00,
		// xor rdi, rdi
		0x48, 0x31, 0xff,
		0x0f, 0x05, // syscall
	)
	if len(code) != codeSize {
		// A test also asserts this, so reaching here means the constants above
		// and the instruction stream disagree.
		return nil, fmt.Errorf("fixture payload code is %d bytes, want %d", len(code), codeSize)
	}
	copy(image[codeOffset:], code)
	copy(image[messageOffset:], message)

	return image, nil
}
