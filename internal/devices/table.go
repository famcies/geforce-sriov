package devices

import (
	"fmt"
	"strconv"
	"strings"
)

// Constants shared with include/gs_devices.h and include/gs_majors.h
// (verified by TestParityWithCHeader).
const (
	Version          = "0.6.3"
	VendorNVIDIA     = 0x10de
	DefaultVFs       = 4
	VFsMax           = 32
	MaxVFs           = VFsMax
	VFsCeilingHidden = 4
	MaxPFs           = 32
	PCIDomainMax     = 0x7fffffff
	SlotFns          = 8
	ARIFns           = 256
	MSIXHideBit      = 29
	ExtCapIDARI      = 0x000e
	ExtCapIDSRIOV    = 0x0010
	CapIDMSIX        = 0x11
	PresentedSubBase = 0x1000
	WindowsMajorSpan = 2
)

// AdmittedMajors and GrCapsMajors mirror GS_ADMITTED_MAJORS and GS_GR_CAPS_MAJORS
// in include/gs_majors.h.
var (
	AdmittedMajors = []int{580, 620}
	GrCapsMajors   = []int{580, 620}
)

// Generation identifies an NVIDIA GPU architecture family.
type Generation uint8

const (
	GenAmpere Generation = iota
	GenAda
	GenBlackwell
)

func (g Generation) String() string {
	switch g {
	case GenAmpere:
		return "Ampere"
	case GenAda:
		return "Ada"
	case GenBlackwell:
		return "Blackwell"
	default:
		return "unknown"
	}
}

// HiddenCaps reports whether cards of this generation hide their SR-IOV, ARI,
// and MSI-X capabilities and require the livepatch reveal.
func (g Generation) HiddenCaps() bool {
	return g == GenAmpere || g == GenAda
}

// ARIDecoding reports whether cards of this generation decode 8-bit ARI function
// numbers beyond function 7.
func (g Generation) ARIDecoding() bool {
	return g == GenBlackwell
}

// VFCeiling returns the generation's maximum VF count per physical GPU.
func (g Generation) VFCeiling() int {
	if g.ARIDecoding() {
		return VFsMax
	}
	return VFsCeilingHidden
}

// DisplayIdx39 reports whether the host display of this generation requires the
// display-idx39 binary patch row.
func (g Generation) DisplayIdx39() bool {
	return g == GenAmpere || g == GenAda
}

// Target describes the vGPU board identity presented to nvidia-vgpud for a generation.
type Target struct {
	Device    uint16
	Name      string
	Subsystem uint16 // 0 = keep board subsystem; 0x204e fallback for Blackwell
}

var targets = [...]Target{
	GenAmpere:    {Device: 0x2230, Name: "RTX A6000", Subsystem: 0},
	GenAda:       {Device: 0x26b1, Name: "RTX 6000 Ada", Subsystem: 0},
	GenBlackwell: {Device: 0x2bb5, Name: "RTX PRO 6000 Blackwell Server Edition", Subsystem: 0x204e},
}

// Target returns the vGPU presentation target for this generation.
func (g Generation) Target() Target {
	if int(g) < len(targets) {
		return targets[g]
	}
	return Target{}
}

// IDRange maps an inclusive PCI device ID span to a generation (D193).
type IDRange struct {
	First      uint16
	Last       uint16
	Generation Generation
}

// IDRanges holds the D193 generation ID ranges in ascending order.
var IDRanges = []IDRange{
	{First: 0x2200, Last: 0x25ff, Generation: GenAmpere},
	{First: 0x2600, Last: 0x28ff, Generation: GenAda},
	{First: 0x2b00, Last: 0x2fff, Generation: GenBlackwell},
}

// Device describes one NVIDIA PCI device entry (listed or D193-inferred).
type Device struct {
	ID          uint16
	SRIOVPos    uint16 // 0x0bcc on Ampere/Ada, 0 on Blackwell
	ARIPos      uint16 // 0x0c14 on Ampere/Ada, 0 on Blackwell
	MSIXPos     uint16 // 0x00c8 on Ampere/Ada, 0 on Blackwell
	MSIXHidePos uint16 // 0x041c on Ampere/Ada, 0 on Blackwell
	TotalVFs    uint16 // hardware dump default; 0 = read live
	Generation  Generation
	Laptop      bool
	Listed      bool // true for table rows, false for D193 inferred rows
	Die         string
	Name        string
}

func hiddenRow(id uint16, gen Generation, die, name string, tvfs uint16, laptop, listed bool) Device {
	return Device{
		ID:          id,
		SRIOVPos:    0x0bcc,
		ARIPos:      0x0c14,
		MSIXPos:     0x00c8,
		MSIXHidePos: 0x041c,
		TotalVFs:    tvfs,
		Generation:  gen,
		Laptop:      laptop,
		Listed:      listed,
		Die:         die,
		Name:        name,
	}
}

func ampereEntry(id uint16, die, name string) Device {
	return hiddenRow(id, GenAmpere, die, name, 16, false, true)
}

func ampereLaptopEntry(id uint16, die, name string) Device {
	return hiddenRow(id, GenAmpere, die, name, 16, true, true)
}

func adaEntry(id uint16, die, name string, tvfs uint16) Device {
	return hiddenRow(id, GenAda, die, name, tvfs, false, true)
}

func adaLaptopEntry(id uint16, die, name string, tvfs uint16) Device {
	return hiddenRow(id, GenAda, die, name, tvfs, true, true)
}

func blackwellEntry(id uint16, die, name string) Device {
	return Device{ID: id, Generation: GenBlackwell, Listed: true, Die: die, Name: name}
}

func blackwellLaptopEntry(id uint16, die, name string) Device {
	return Device{ID: id, Generation: GenBlackwell, Laptop: true, Listed: true, Die: die, Name: name}
}

// deviceTable mirrors gs_devices[] in include/gs_devices.h verbatim.
var deviceTable = []Device{
	// GA102
	ampereEntry(0x2200, "GA102", "GA102"),
	ampereEntry(0x2203, "GA102", "GeForce RTX 3090 Ti"),
	ampereEntry(0x2204, "GA102", "GeForce RTX 3090"),
	ampereEntry(0x2205, "GA102", "GeForce RTX 3080 Ti 20GB"),
	ampereEntry(0x2206, "GA102", "GeForce RTX 3080"),
	ampereEntry(0x2207, "GA102", "GeForce RTX 3070 Ti"),
	ampereEntry(0x2208, "GA102", "GeForce RTX 3080 Ti"),
	ampereEntry(0x220a, "GA102", "GeForce RTX 3080 12GB"),
	ampereEntry(0x220d, "GA102", "CMP 90HX"),
	ampereEntry(0x2216, "GA102", "GeForce RTX 3080 LHR"),
	ampereEntry(0x222b, "GA102", "GeForce RTX 3090 Engineering Sample"),
	ampereEntry(0x222f, "GA102", "GeForce RTX 3080 11GB / 12GB Engineering Sample"),
	ampereEntry(0x2230, "GA102GL", "RTX A6000"),
	ampereEntry(0x2231, "GA102GL", "RTX A5000"),
	ampereEntry(0x2232, "GA102GL", "RTX A4500"),
	ampereEntry(0x2233, "GA102GL", "RTX A5500"),
	ampereEntry(0x2235, "GA102GL", "A40"),
	ampereEntry(0x2236, "GA102GL", "A10"),
	ampereEntry(0x2237, "GA102GL", "A10G"),
	ampereEntry(0x2238, "GA102GL", "A10M"),
	ampereEntry(0x223f, "GA102GL", "GA102GL"),

	// GA103
	ampereEntry(0x2414, "GA103", "GeForce RTX 3060 Ti"),

	// GA104
	ampereEntry(0x2480, "GA104", "Reserved Dev ID A"),
	ampereEntry(0x2482, "GA104", "GeForce RTX 3070 Ti"),
	ampereEntry(0x2483, "GA104", "GA104"),
	ampereEntry(0x2484, "GA104", "GeForce RTX 3070"),
	ampereEntry(0x2486, "GA104", "GeForce RTX 3060 Ti"),
	ampereEntry(0x2487, "GA104", "GeForce RTX 3060"),
	ampereEntry(0x2488, "GA104", "GeForce RTX 3070 LHR"),
	ampereEntry(0x2489, "GA104", "GeForce RTX 3060 Ti LHR"),
	ampereEntry(0x248a, "GA104", "CMP 70HX"),
	ampereEntry(0x248c, "GA104", "GeForce RTX 3070 Ti"),
	ampereEntry(0x248d, "GA104", "GeForce RTX 3070"),
	ampereEntry(0x248e, "GA104", "GeForce RTX 3060 Ti"),
	ampereLaptopEntry(0x249c, "GA104", "GeForce RTX 3080 Laptop GPU"),
	ampereLaptopEntry(0x249d, "GA104", "GeForce RTX 3070 Laptop GPU"),
	ampereLaptopEntry(0x24a0, "GA104", "GeForce RTX 3070 Ti Laptop GPU"),
	ampereEntry(0x24ac, "GA104", "GeForce RTX 30x0 Engineering Sample"),
	ampereEntry(0x24ad, "GA104", "GeForce RTX 3060 Engineering Sample"),
	ampereEntry(0x24af, "GA104", "GeForce RTX 3070 Engineering Sample"),
	ampereEntry(0x24b0, "GA104", "RTX A4000"),
	ampereEntry(0x24b1, "GA104GL", "RTX A4000H"),
	ampereLaptopEntry(0x24b6, "GA104", "RTX A5000 Laptop GPU"),
	ampereEntry(0x24bf, "GA104", "GeForce RTX 3070 Engineering Sample"),
	ampereEntry(0x24c0, "GA104", "Initial Dev ID B"),
	ampereEntry(0x24c7, "GA104", "GeForce RTX 3060 8GB"),
	ampereEntry(0x24c8, "GA104", "GeForce RTX 3070 GDDR6X"),
	ampereEntry(0x24c9, "GA104", "GeForce RTX 3060 Ti GDDR6X"),
	ampereLaptopEntry(0x24dc, "GA104", "GeForce RTX 3080 Laptop GPU"),
	ampereLaptopEntry(0x24dd, "GA104", "GeForce RTX 3070 Laptop GPU"),
	ampereLaptopEntry(0x24e0, "GA104", "GeForce RTX 3070 Ti Laptop GPU"),

	// GA106
	ampereEntry(0x2501, "GA106", "GeForce RTX 3060"),
	ampereEntry(0x2503, "GA106", "GeForce RTX 3060"),
	ampereEntry(0x2504, "GA106", "GeForce RTX 3060 LHR"),
	ampereEntry(0x2505, "GA106", "GA106"),
	ampereEntry(0x2507, "GA106", "GeForce RTX 3050"),
	ampereEntry(0x2508, "GA106", "GeForce RTX 3050 OEM"),
	ampereEntry(0x2509, "GA106", "GeForce RTX 3060 12GB Rev. 2"),
	ampereLaptopEntry(0x2520, "GA106", "GeForce RTX 3060 Laptop GPU"),
	ampereLaptopEntry(0x2523, "GA106", "GeForce RTX 3050 Ti Laptop GPU"),
	ampereEntry(0x252f, "GA106", "GeForce RTX 3060 Engineering Sample"),
	ampereEntry(0x2531, "GA106", "RTX A2000"),
	ampereEntry(0x2544, "GA106", "GeForce RTX 3060"),
	ampereLaptopEntry(0x2560, "GA106", "GeForce RTX 3060 Laptop GPU"),
	ampereEntry(0x2571, "GA106", "RTX A2000 12GB"),

	// GA107
	ampereEntry(0x2582, "GA107", "GeForce RTX 3050 8GB"),
	ampereEntry(0x2583, "GA107", "GeForce RTX 3050 4GB"),
	ampereEntry(0x2584, "GA107", "GeForce RTX 3050 6GB"),
	ampereLaptopEntry(0x25a0, "GA107", "GeForce RTX 3050 Ti Laptop GPU"),
	ampereLaptopEntry(0x25a2, "GA107", "GeForce RTX 3050 Laptop GPU"),
	ampereEntry(0x25a3, "GA107", "GA107"),
	ampereEntry(0x25a4, "GA107", "GA107"),
	ampereEntry(0x25af, "GA107", "GeForce RTX 3050 Engineering Sample"),
	ampereEntry(0x25b0, "GA107GL", "RTX A1000"),
	ampereEntry(0x25b2, "GA107GL", "RTX A400"),
	ampereEntry(0x25b6, "GA107GL", "A2 / A16"),
	ampereLaptopEntry(0x25b9, "GA107", "RTX A1000 Laptop GPU"),
	ampereLaptopEntry(0x25ba, "GA107", "RTX A2000 8GB Laptop GPU"),
	ampereLaptopEntry(0x25ec, "GA107", "GeForce RTX 3050 6GB Laptop GPU"),

	// AD102
	adaEntry(0x2681, "AD102", "RTX TITAN Ada", 1),
	adaEntry(0x2684, "AD102", "GeForce RTX 4090", 1),
	adaEntry(0x2685, "AD102", "GeForce RTX 4090 D", 1),
	adaEntry(0x2689, "AD102", "GeForce RTX 4070 Ti SUPER", 1),
	adaEntry(0x26af, "AD102", "PG137", 1),
	adaEntry(0x26b1, "AD102GL", "RTX 6000 Ada Generation", 32),
	adaEntry(0x26b2, "AD102GL", "RTX 5000 Ada Generation", 16),
	adaEntry(0x26b3, "AD102GL", "RTX 5880 Ada Generation", 32),
	adaEntry(0x26b5, "AD102GL", "L40", 32),
	adaEntry(0x26b7, "AD102GL", "L20", 32),
	adaEntry(0x26b8, "AD102GL", "L40G", 32),
	adaEntry(0x26b9, "AD102GL", "L40S", 32),
	adaEntry(0x26ba, "AD102GL", "L20", 32),
	adaEntry(0x26bb, "AD102GL", "L30", 32),
	adaEntry(0x26f5, "AD102GL", "L40 CNX", 32),

	// AD103
	adaEntry(0x2702, "AD103", "GeForce RTX 4080 SUPER", 1),
	adaEntry(0x2703, "AD103", "GeForce RTX 4080 SUPER", 1),
	adaEntry(0x2704, "AD103", "GeForce RTX 4080", 1),
	adaEntry(0x2705, "AD103", "GeForce RTX 4070 Ti SUPER", 1),
	adaEntry(0x2709, "AD103", "GeForce RTX 4070", 1),
	adaLaptopEntry(0x2717, "AD103", "GeForce RTX 4090 Laptop GPU", 1),
	adaLaptopEntry(0x2757, "AD103", "GeForce RTX 4090 Laptop GPU", 1),

	// AD104
	adaEntry(0x2782, "AD104", "GeForce RTX 4070 Ti", 1),
	adaEntry(0x2783, "AD104", "GeForce RTX 4070 SUPER", 1),
	adaEntry(0x2785, "AD104", "AC AD104 20GB", 1),
	adaEntry(0x2786, "AD104", "GeForce RTX 4070", 1),
	adaEntry(0x2788, "AD104", "GeForce RTX 4060 Ti", 1),
	adaEntry(0x27b0, "AD104GL", "RTX 4000 SFF Ada Generation", 1),
	adaEntry(0x27b1, "AD104", "RTX 4500 Ada Generation", 1),
	adaEntry(0x27b2, "AD104", "RTX 4000 Ada Generation", 1),
	adaEntry(0x27b6, "AD104GL", "L2", 16),
	adaEntry(0x27b7, "AD104GL", "L16", 16),
	adaEntry(0x27b8, "AD104GL", "L4", 16),
	adaLaptopEntry(0x27e0, "AD104", "GeForce RTX 4080 Laptop GPU", 1),

	// AD106, AD107
	adaEntry(0x2803, "AD106", "GeForce RTX 4060 Ti", 1),
	adaEntry(0x2805, "AD106", "GeForce RTX 4060 Ti 16GB", 1),
	adaEntry(0x2808, "AD106", "GeForce RTX 4060", 1),
	adaLaptopEntry(0x2820, "AD106", "GeForce RTX 4070 Laptop GPU", 1),
	adaLaptopEntry(0x2860, "AD106", "GeForce RTX 4070 Laptop GPU", 1),
	adaEntry(0x2882, "AD107", "GeForce RTX 4060", 1),
	adaLaptopEntry(0x28a0, "AD107", "GeForce RTX 4060 Laptop GPU", 1),
	adaLaptopEntry(0x28a1, "AD107", "GeForce RTX 4050 Laptop GPU", 1),
	adaEntry(0x28b0, "AD107", "RTX 2000 / 2000E Ada Generation", 16),
	adaLaptopEntry(0x28b8, "AD107", "RTX 2000 Ada Laptop GPU", 1),
	adaLaptopEntry(0x28e0, "AD107", "GeForce RTX 4060 Laptop GPU", 1),
	adaLaptopEntry(0x28e1, "AD107", "GeForce RTX 4050 Laptop GPU", 1),

	// Laptop and embedded IDs without config-space dumps
	ampereLaptopEntry(0x2420, "GA103M", "GeForce RTX 3080 Ti Mobile"),
	ampereLaptopEntry(0x2438, "GA103GLM", "RTX A5500 Laptop GPU"),
	ampereLaptopEntry(0x2460, "GA103M", "GeForce RTX 3080 Ti Laptop GPU"),
	ampereLaptopEntry(0x249f, "GA104M", "GA104M"),
	ampereLaptopEntry(0x24a4, "GA104M", "GA104M"),
	ampereLaptopEntry(0x24b7, "GA104", "RTX A4000 Mobile"),
	ampereLaptopEntry(0x24b8, "GA104", "RTX A3000 Mobile"),
	ampereLaptopEntry(0x24b9, "GA104", "RTX A3000 12GB Laptop GPU"),
	ampereLaptopEntry(0x24ba, "GA104", "RTX A4500 Laptop GPU"),
	ampereLaptopEntry(0x24bb, "GA104", "RTX A3000 Laptop GPU"),
	ampereLaptopEntry(0x24df, "GA104M", "GA104M"),
	ampereLaptopEntry(0x24fa, "GA104", "RTX A4500 Embedded GPU"),
	ampereLaptopEntry(0x2521, "GA106M", "GeForce RTX 3060 Laptop GPU"),
	ampereLaptopEntry(0x2561, "GA106M", "GeForce RTX 3060 Laptop GPU"),
	ampereLaptopEntry(0x2563, "GA106", "GeForce RTX 3050 Ti Mobile / Max-Q"),
	ampereLaptopEntry(0x25a5, "GA107", "GeForce RTX 3050 Mobile"),
	ampereLaptopEntry(0x25a6, "GA107", "GeForce MX570"),
	ampereLaptopEntry(0x25a7, "GA107", "GeForce MX570"),
	ampereLaptopEntry(0x25a9, "GA107", "GeForce RTX 2050"),
	ampereLaptopEntry(0x25aa, "GA107M", "GeForce MX570 A"),
	ampereLaptopEntry(0x25ab, "GA107", "GeForce RTX 3050 4GB Laptop GPU"),
	ampereLaptopEntry(0x25ac, "GA107", "GeForce RTX 3050 6GB Laptop GPU"),
	ampereLaptopEntry(0x25ad, "GA107", "GeForce RTX 2050"),
	ampereLaptopEntry(0x25b5, "GA107GLM", "RTX A4 Mobile"),
	ampereLaptopEntry(0x25b8, "GA107", "RTX A2000 Mobile"),
	ampereLaptopEntry(0x25bb, "GA107", "RTX A500 Laptop GPU"),
	ampereLaptopEntry(0x25bc, "GA107", "RTX A1000 6GB Laptop GPU"),
	ampereLaptopEntry(0x25bd, "GA107", "RTX A500 Laptop GPU"),
	ampereLaptopEntry(0x25e0, "GA107", "GeForce RTX 3050 Ti Mobile"),
	ampereLaptopEntry(0x25e2, "GA107", "GeForce RTX 3050 Mobile"),
	ampereLaptopEntry(0x25e5, "GA107", "GeForce RTX 3050 Mobile"),
	ampereLaptopEntry(0x25ed, "GA107", "GeForce RTX 2050"),
	ampereLaptopEntry(0x25f9, "GA107", "RTX A1000 Embedded GPU"),
	ampereLaptopEntry(0x25fa, "GA107", "RTX A2000 Embedded GPU"),
	ampereLaptopEntry(0x25fb, "GA107", "RTX A500 Embedded GPU"),
	adaLaptopEntry(0x2730, "AD103", "RTX 5000 Ada Generation Laptop GPU", 1),
	adaLaptopEntry(0x2770, "AD103", "RTX 5000 Ada Generation Embedded GPU", 1),
	adaLaptopEntry(0x27a0, "AD104", "GeForce RTX 4080 Max-Q / Mobile", 1),
	adaLaptopEntry(0x27ba, "AD104", "RTX 4000 Ada Generation Laptop GPU", 1),
	adaLaptopEntry(0x27bb, "AD104", "RTX 3500 Ada Generation Laptop GPU", 1),
	adaLaptopEntry(0x27fa, "AD104GLM", "RTX 4000 Ada Generation Embedded GPU", 1),
	adaLaptopEntry(0x27fb, "AD104", "RTX 3500 Ada Generation Embedded GPU", 1),
	adaLaptopEntry(0x2822, "AD106M", "GeForce RTX 3050 A Laptop GPU", 1),
	adaLaptopEntry(0x2838, "AD106", "RTX 3000 Ada Generation Laptop GPU", 1),
	adaLaptopEntry(0x2878, "AD106GLM", "RTX 3000 Ada Generation Embedded GPU", 1),
	adaLaptopEntry(0x28a3, "AD107M", "GeForce RTX 3050 A Laptop GPU", 1),
	adaLaptopEntry(0x28b9, "AD107", "RTX 1000 Ada Generation Laptop GPU", 1),
	adaLaptopEntry(0x28ba, "AD107", "RTX 500 Ada Generation Laptop GPU", 1),
	adaLaptopEntry(0x28bb, "AD107", "RTX 500 Ada Generation Laptop GPU", 1),
	adaLaptopEntry(0x28e3, "AD107", "GeForce RTX 3050 A Laptop GPU", 1),
	adaLaptopEntry(0x28f8, "AD107GLM", "RTX 2000 Ada Generation Embedded GPU", 1),

	// GB202
	blackwellEntry(0x2b85, "GB202", "GeForce RTX 5090"),
	blackwellEntry(0x2b87, "GB202", "GeForce RTX 5090 D"),
	blackwellEntry(0x2b8c, "GB202", "GeForce RTX 5090 D v2"),
	blackwellEntry(0x2bb1, "GB202GL", "RTX PRO 6000 Blackwell Workstation Edition"),
	blackwellEntry(0x2bb3, "GB202GL", "RTX PRO 5000 Blackwell"),
	blackwellEntry(0x2bb4, "GB202GL", "RTX PRO 6000 Blackwell Max-Q Workstation Edition"),
	blackwellEntry(0x2bb5, "GB202GL", "RTX PRO 6000 Blackwell Server Edition"),

	// GB203
	blackwellEntry(0x2c02, "GB203", "GeForce RTX 5080"),
	blackwellEntry(0x2c05, "GB203", "GeForce RTX 5070 Ti"),
	blackwellLaptopEntry(0x2c18, "GB203M", "GeForce RTX 5090 Laptop GPU"),
	blackwellLaptopEntry(0x2c19, "GB203M", "GeForce RTX 5080 Laptop GPU"),
	blackwellEntry(0x2c2c, "GB203", "GB6-256(N22W-ES-A1)"),
	blackwellEntry(0x2c31, "GB203GL", "RTX PRO 4500 Blackwell"),
	blackwellEntry(0x2c33, "GB203GL", "RTX PRO 4000 Blackwell SFF Edition"),
	blackwellEntry(0x2c34, "GB203GL", "RTX PRO 4000 Blackwell"),
	blackwellLaptopEntry(0x2c38, "GB203GLM", "RTX PRO 5000 Blackwell Generation Laptop GPU"),
	blackwellLaptopEntry(0x2c39, "GB203GLM", "RTX PRO 4000 Blackwell Generation Laptop GPU"),
	blackwellLaptopEntry(0x2c58, "GB203M", "GeForce RTX 5090 Laptop GPU"),
	blackwellLaptopEntry(0x2c59, "GB203M", "GeForce RTX 5080 Laptop GPU"),
	blackwellLaptopEntry(0x2c77, "GB203GLM", "RTX PRO 5000 Blackwell Embedded GPU"),
	blackwellLaptopEntry(0x2c79, "GB203GLM", "RTX PRO 4000 Blackwell Embedded GPU"),

	// GB206
	blackwellEntry(0x2d04, "GB206", "GeForce RTX 5060 Ti"),
	blackwellEntry(0x2d05, "GB206", "GeForce RTX 5060"),
	blackwellLaptopEntry(0x2d18, "GB206M", "GeForce RTX 5070 Laptop GPU"),
	blackwellLaptopEntry(0x2d19, "GB206M", "GeForce RTX 5060 Laptop GPU"),
	blackwellEntry(0x2d2c, "GB206", "GB6-128 (N22Y-ES-A1)"),
	blackwellEntry(0x2d30, "GB206GL", "RTX PRO 2000 Blackwell"),
	blackwellLaptopEntry(0x2d39, "GB206GLM", "RTX PRO 2000 Blackwell Generation Laptop GPU"),
	blackwellLaptopEntry(0x2d58, "GB206M", "GeForce RTX 5070 Laptop GPU"),
	blackwellLaptopEntry(0x2d59, "GB206M", "GeForce RTX 5060 Laptop GPU"),
	blackwellLaptopEntry(0x2d79, "GB206GLM", "RTX PRO 2000 Blackwell Embedded GPU"),

	// GB207
	blackwellEntry(0x2d83, "GB207", "GeForce RTX 5050"),
	blackwellLaptopEntry(0x2d98, "GB207M", "GeForce RTX 5050 Laptop GPU"),
	blackwellLaptopEntry(0x2db8, "GB207GLM", "RTX PRO 1000 Blackwell Generation Laptop GPU"),
	blackwellLaptopEntry(0x2db9, "GB207GLM", "RTX PRO 500 Blackwell Generation Laptop GPU"),
	blackwellLaptopEntry(0x2dd8, "GB207M", "GeForce RTX 5050 Laptop GPU"),
	blackwellLaptopEntry(0x2df9, "GB207GLM", "RTX PRO 500 Blackwell Embedded GPU"),

	// GB205
	blackwellEntry(0x2f04, "GB205", "GeForce RTX 5070"),
	blackwellLaptopEntry(0x2f18, "GB205M", "GeForce RTX 5070 Ti Laptop GPU"),
	blackwellLaptopEntry(0x2f38, "GB205GLM", "RTX PRO 3000 Blackwell Generation Laptop GPU"),
	blackwellLaptopEntry(0x2f58, "GB205M", "GeForce RTX 5070 Ti Laptop GPU"),
}

var deviceIndex map[uint16]Device

func init() {
	deviceIndex = make(map[uint16]Device, len(deviceTable))
	for _, d := range deviceTable {
		deviceIndex[d.ID] = d
	}
}

// All returns a copy of the full device table.
func All() []Device {
	out := make([]Device, len(deviceTable))
	copy(out, deviceTable)
	return out
}

// Lookup returns the exact table entry if deviceID is listed.
func Lookup(deviceID uint16) (Device, bool) {
	d, ok := deviceIndex[deviceID]
	return d, ok
}

// InRange reports whether deviceID falls inside a known generation range.
func InRange(deviceID uint16) bool {
	for _, r := range IDRanges {
		if deviceID >= r.First && deviceID <= r.Last {
			return true
		}
	}
	return false
}

// Infer returns a D193 generation-inferred Device for an unlisted PCI device ID.
// Never fails: IDs between ranges map to the nearest generation above, and IDs
// above the last range map to the newest generation.
func Infer(deviceID uint16) Device {
	gen := IDRanges[len(IDRanges)-1].Generation
	for _, r := range IDRanges {
		if deviceID <= r.Last {
			gen = r.Generation
			break
		}
	}
	if gen.HiddenCaps() {
		return hiddenRow(deviceID, gen, "unlisted", "NVIDIA GPU", 0, false, false)
	}
	return Device{
		ID:         deviceID,
		Generation: gen,
		Listed:     false,
		Die:        "unlisted",
		Name:       "NVIDIA GPU",
	}
}

// Entry returns the listed Device if present, otherwise its D193 inferred row.
func Entry(deviceID uint16) Device {
	if d, ok := Lookup(deviceID); ok {
		return d
	}
	return Infer(deviceID)
}

// UnlistedWarning formats the standard D193 warning for an unlisted device ID.
func UnlistedWarning(deviceID uint16) string {
	d := Infer(deviceID)
	tail := ""
	if !InRange(deviceID) {
		tail = " (its device ID is outside every known generation range: the nearest generation above it, or the newest)"
	}
	return fmt.Sprintf("10de:%04x is not in the tested list; it is treated as %s%s", deviceID, d.Generation, tail)
}

// VersionMajor extracts the leading major version from "<digits>.<...>", or 0 if invalid.
func VersionMajor(ver string) int {
	if ver == "" || ver[0] < '0' || ver[0] > '9' {
		return 0
	}
	majorStr, _, hasDot := strings.Cut(ver, ".")
	if !hasDot || majorStr == "" {
		return 0
	}
	for i := 0; i < len(majorStr); i++ {
		if majorStr[i] < '0' || majorStr[i] > '9' {
			return 0
		}
	}
	v, err := strconv.Atoi(majorStr)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

// IsAdmittedMajor reports whether major is in AdmittedMajors.
func IsAdmittedMajor(major int) bool {
	for _, m := range AdmittedMajors {
		if m == major {
			return true
		}
	}
	return false
}

// IsAdmittedVersion reports whether driver version ver belongs to an admitted major.
func IsAdmittedVersion(ver string) bool {
	return IsAdmittedMajor(VersionMajor(ver))
}

// NeedsGrCapsMajor reports whether host driver major needs the plugin-gr-caps patch (R580 and R620).
func NeedsGrCapsMajor(major int) bool {
	for _, m := range GrCapsMajors {
		if m == major {
			return true
		}
	}
	return false
}

// NeedsGrCaps reports whether driver version ver needs the plugin-gr-caps patch (R580 and R620).
func NeedsGrCaps(ver string) bool {
	return NeedsGrCapsMajor(VersionMajor(ver))
}

// WindowsHostMajor returns the admitted host major corresponding to a Windows
// guest driver version ver, or 0 if none matches.
func WindowsHostMajor(ver string) int {
	major := VersionMajor(ver)
	for _, m := range AdmittedMajors {
		if major >= m && major <= m+WindowsMajorSpan {
			return m
		}
	}
	return 0
}
