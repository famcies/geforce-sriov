/* SPDX-License-Identifier: GPL-2.0-only OR MIT */
/*
 * geforce-sriov device table: the only place that names a GeForce card.
 *
 * Shared by the kernel livepatch (kernel/geforce_sriov.c), the CLI and the
 * identity hook. It uses only plain C types and needs no header, so it builds
 * unchanged in the kernel and in user space.
 *
 * Every entry is one exact PCI device ID; the table is enrichment (display
 * name, TotalVFs, hidden-capability offsets), not a gate. It lists every
 * Ampere, Ada and Blackwell GPU ID in pci.ids (professional, datacenter and
 * engineering-sample IDs included, so that no such card meets the unlisted
 * warning); the rows without their own config-space dump take their
 * generation's layout, and D194 skips the patches a card does not need. An
 * NVIDIA ID that is not listed is treated as the generation whose ID range
 * holds it (gs_device_infer(), D193), with a warning from every component.
 *
 * What an entry claims, and what it does not
 * ------------------------------------------
 * - Hidden capability positions come from public raw config-space dumps of
 *   cards with that ID. They show the *shape* of the capability on cards of
 *   that ID; they do not show that SR-IOV works there.
 *   The kernel module re-reads and validates every header on the running card
 *   before it uses a position, and does nothing when the header does not match.
 * - An entry names a device ID the components act on; it does not certify
 *   every board with that ID. Every listed card is supported, the laptop rows
 *   included (see the note above gs_devices[]); the evidence is in
 *   docs/ampere.md and docs/ada.md (Status and testing).
 * - An Ada card whose hardware TotalVFs is 1 is presented with
 *   GS_DEFAULT_VFS VFs (gs_vf_ceiling()).
 * - The vGPU target presented to nvidia-vgpud depends on the generation only
 *   (gs_targets[], gs_target_of()). Exposing a capability is not the same as
 *   a working vGPU.
 *
 * Fields
 * ------
 * device            PCI device ID (vendor is always GS_VENDOR_NVIDIA)
 * sriov_pos         hidden (unlinked) SR-IOV extended capability offset; 0 on Blackwell (not hidden)
 * ari_pos           hidden ARI extended capability offset; 0 on Blackwell
 * msix_pos          MSI-X capability offset in the standard chain; 0 on Blackwell
 * msix_hide_pos     config dword whose bit GS_MSIX_HIDE_BIT unlinks MSI-X; 0 on Blackwell
 * totalvfs          hardware TotalVFs in the public dumps of this ID (the
 *                   card's own default; the module reads the real register); 0 on Blackwell: read from the card
 * generation        enum gs_generation; it decides the vGPU target
 * laptop            1 on a laptop row (GS_AMPERE_LAPTOP_ENTRY, GS_ADA_LAPTOP_ENTRY):
 *                   the CLI adds its laptop power guards (runtime D3cold) for it
 * die, name         display strings
 */
#ifndef GS_DEVICES_H
#define GS_DEVICES_H

#define GS_VERSION		"0.6.3"
#define GS_VENDOR_NVIDIA	0x10deu

/*
 * VFs per card when no count is configured, on every generation (module parameter vfs, config keys vfs= and
 * vfs.<address>=; 4 is the default, not a cap).
 */
#define GS_DEFAULT_VFS		4u

/*
 * Size of every VF array and the most VFs a key, a flag or a module parameter accepts: the most time-sliced vGPUs NVIDIA's driver
 * runs on one physical GPU, NVA081_MAX_VGPU_PER_PGPU_NON_MIG (32 in the ctrla081.h of open-gpu-kernel-modules 580.159.03 and
 * 595.91.07; no time-sliced type of NVIDIA's own type tables of 580.159.01 and 620.70.04 lists more, the 96 GB RTX PRO 6000 DC-2B
 * included). A bound of NVIDIA's vGPU software, not of PCI: ARI numbers 256 functions on a bus (GS_ARI_FNS), the driver's VF
 * arrays hold MAX_VF_COUNT_PER_GPU (64) and the driver patch writes the count as one byte. The most VFs a card presents is derived
 * per card below it (gs_card_vf_ceiling()).
 */
#define GS_VFS_MAX		32u

/*
 * The most VFs one card of a generation may present (gs_generation_vf_ceiling()), from whether the GPU decodes ARI function numbers:
 *   no  (Ampere, Ada)  GS_VFS_CEILING_HIDDEN, 4: the GPU decodes function bits 2:0 only and the hidden SR-IOV header puts the first
 *                      VF at function 4, so functions 4-7 of the PF's slot are the VFs that exist.
 *   yes (Blackwell)    GS_VFS_MAX: the first VF is at function 2 and the card decodes ARI function numbers behind a port that
 *                      forwards ARI (measured: 8 VFs on functions 2-9, three guests on functions 7-9). The count a
 *                      card can present is derived at run time below this bound: the instances its memory holds of its smallest
 *                      type, the free functions of its slot with or without ARI and the address space above it (gs_card_vfs()).
 */
#define GS_VFS_CEILING_HIDDEN		4u

/*
 * Most physical functions one module load / one config may list. Big hosts carry 8 or 10 GPUs and
 * the densest known boards 16; 32 is a ceiling no real host reaches. The arrays it sizes (kernel
 * module, hook, CLI) total a few hundred bytes, and every text buffer derives from it. The kernel
 * caps a charp module parameter at 1024 bytes (param_set_charp), so the list must stay below that:
 * GS_BDF_LIST_STR_SIZE is 32 * 17 = 544 bytes; 64 cards would make 1088 and could not be passed.
 */
#define GS_MAX_PFS		32u

/*
 * PCI addresses are written as Linux names them ("%04x:%02x:%02x.%d", see
 * pci_name()): the domain takes 4 to 8 lowercase hex digits (more than 4
 * only when the value needs them, e.g. 10000 behind Intel VMD). Linux keeps
 * the domain in an int (pci_domain_nr()), so no domain exceeds 0x7fffffff.
 * Sizes include the terminating NUL:
 *   GS_BDF_STR_SIZE       "dddddddd:bb:ss.f"
 *   GS_BUS_STR_SIZE       "dddddddd:bb" (as in /sys/class/pci_bus)
 *   GS_BDF_LIST_STR_SIZE  GS_MAX_PFS BDFs separated by commas
 */
#define GS_PCI_DOMAIN_MAX	0x7fffffffu
#define GS_BDF_STR_SIZE		17u
#define GS_BUS_STR_SIZE		12u
#define GS_BDF_LIST_STR_SIZE	(GS_MAX_PFS * GS_BDF_STR_SIZE)

/*
 * PCI functions per slot without ARI. Every listed card is held to them
 * (docs/ampere.md#known-limits).
 */
#define GS_SLOT_FNS		8u
/* The functions an ARI bus numbers (PCIe ARI: an 8-bit function number, slot * 8 + function), the width of the function masks. */
#define GS_ARI_FNS		256u

/* The functions in use on a bus or in a slot: bit n of w[n / 64] for function n. */
struct gs_fn_mask {
	unsigned long long w[GS_ARI_FNS / 64];
};

static inline void gs_fn_mask_set(struct gs_fn_mask *m, unsigned int fn)
{
	if (fn < GS_ARI_FNS)
		m->w[fn / 64] |= 1ull << (fn % 64);
}

static inline int gs_fn_mask_test(const struct gs_fn_mask *m, unsigned int fn)
{
	return fn < GS_ARI_FNS && (m->w[fn / 64] >> (fn % 64) & 1);
}

/* Append decimal @v (below 1000) at @*at of @buf, which has room for it. */
static inline void gs_fn_put_num(char *buf, unsigned int *at, unsigned int v)
{
	unsigned int d = v >= 100 ? 3 : v >= 10 ? 2 : 1, i;

	for (i = d; i; i--, v /= 10)
		buf[*at + i - 1] = (char)('0' + v % 10);
	*at += d;
}

/*
 * The functions of @m below @fns as a list ("0, 8-9"; "none"), NUL-terminated in @buf of @len bytes (at least 8, so that one entry
 * "255-255" fits), cut at a whole entry when the rest does not fit. No libc: the kernel module and the CLI print it alike.
 */
static inline void gs_fn_mask_text(const struct gs_fn_mask *m, unsigned int fns, char *buf, unsigned int len)
{
	unsigned int fn, last, at = 0;

	if (len < 8)
		return;
	for (fn = 0; fn < fns; fn = last + 1) {
		char one[12];
		unsigned int n = 0, i;

		last = fn;
		if (!gs_fn_mask_test(m, fn))
			continue;
		while (last + 1 < fns && gs_fn_mask_test(m, last + 1))
			last++;
		gs_fn_put_num(one, &n, fn);
		if (last > fn) {
			one[n++] = '-';
			gs_fn_put_num(one, &n, last);
		}
		if (at + (at ? 2 : 0) + n + 1 > len)
			break;
		if (at) {
			buf[at++] = ',';
			buf[at++] = ' ';
		}
		for (i = 0; i < n; i++)
			buf[at++] = one[i];
	}
	if (!at) {
		buf[at++] = 'n';
		buf[at++] = 'o';
		buf[at++] = 'n';
		buf[at++] = 'e';
	}
	buf[at] = '\0';
}

/*
 * 0x41C bit 29 is NV_XVE_PRIV_MISC_1_CYA_HIDE_MSIX_CAP in NVIDIA's GA102 XVE
 * register manual. Bit set = MSI-X unlinked from the standard chain; clearing
 * it relinks MSI-X at 0xC8. A bus remove/rescan keeps the cleared value, and
 * FLR or secondary-bus reset sets it again
 * (docs/technical-reference.md#the-kernel-module).
 */
#define GS_MSIX_HIDE_BIT	29u

/* PCIe extended capability IDs used by the table (PCIe base spec). */
#define GS_EXT_CAP_ID_ARI	0x000eu
#define GS_EXT_CAP_ID_SRIOV	0x0010u
/* PCI capability ID of MSI-X. */
#define GS_CAP_ID_MSIX		0x11u

enum gs_generation { GS_AMPERE, GS_ADA, GS_BLACKWELL };

/*
 * Per-generation traits. All code asks these, never a device ID. Each says what it rests on.
 */

/*
 * Does the card hide its SR-IOV, ARI and MSI-X capabilities so that the livepatch and a remove and rescan are
 * needed: 1 on Ampere and Ada (hidden headers at the table's offsets), 0 on Blackwell, whose standard capability
 * chain shows all three (RTX 5060 Ti, GB206: SR-IOV, ARI and MSI-X linked, TotalVFs 1, first VF offset 2).
 */
static inline int gs_generation_hidden_caps(unsigned int generation)
{
	return generation == GS_AMPERE || generation == GS_ADA;
}

/*
 * Does a card of the generation decode the 8-bit ARI function number, so that its VFs may land beyond function 7? Blackwell:
 * yes, with ARI forwarding on the port above it (measured: 8 VFs on functions 2-9, three guests with CUDA).
 * Ampere and Ada: no, they decode function bits 2:0 only.
 */
static inline int gs_generation_ari_decoding(unsigned int generation)
{
	return generation == GS_BLACKWELL;
}

/* The most VFs one card of the generation may present: 4 without ARI decoding, GS_VFS_MAX with it (derived per card below it). */
static inline unsigned int gs_generation_vf_ceiling(unsigned int generation)
{
	return gs_generation_ari_decoding(generation) ? GS_VFS_MAX : GS_VFS_CEILING_HIDDEN;
}

/*
 * Does the host display of a card of the generation need the display-idx39 row: 1 on Ada and Ampere, 0 on Blackwell. On a vGPU
 * host NVIDIA's driver sets one display-engine register bit that a host without vGPU clears; with it set, an Ada card's display
 * core never fetches (measured, boot 6), and Ampere has the form 0.4.x shipped. A Blackwell card drives the host desktop with
 * the bit set (measured), so it keeps NVIDIA's behaviour.
 */
static inline int gs_generation_display_idx39(unsigned int generation)
{
	return generation == GS_AMPERE || generation == GS_ADA;
}

struct gs_device {
	unsigned short device;
	unsigned short sriov_pos;
	unsigned short ari_pos;
	unsigned short msix_pos;
	unsigned short msix_hide_pos;
	unsigned short totalvfs;
	unsigned char generation;
	unsigned char laptop;
	const char *die;
	const char *name;
};

/*
 * Ampere (GA10x): 0xBB0 ReBAR header c1c10015 links to 0xC1C and skips a
 * hidden SR-IOV header c1410010 at 0xBCC (TotalVFs 16, first VF offset 4,
 * stride 1) and a hidden ARI header c1c1000e at 0xC14, in every Ampere GeForce
 * dump checked. MSI-X sits at 0xC8; on every Ampere dump with MSI-X hidden,
 * 0x41C bit 29 is set.
 * The card decodes only 3 bits of PCI function number: only functions 4-7
 * reach distinct VFs, and functions >= 8 alias the PF and its audio function,
 * so gs_vf_geometry_check() refuses VFs there.
 */
/* The hidden-capability row of Ampere and Ada: the same offsets on every die checked (the Ampere and Ada notes). */
#define GS_HIDDEN_ROW(dev, gen, dname, pname, tvfs, lap) \
	{ (dev), 0xbccu, 0xc14u, 0xc8u, 0x41cu, (tvfs), (gen), (lap), (dname), (pname) }
#define GS_AMPERE_ROW(dev, dname, pname, lap) GS_HIDDEN_ROW(dev, GS_AMPERE, dname, pname, 16u, lap)
#define GS_AMPERE_ENTRY(dev, dname, pname) GS_AMPERE_ROW(dev, dname, pname, 0)
#define GS_AMPERE_LAPTOP_ENTRY(dev, dname, pname) GS_AMPERE_ROW(dev, dname, pname, 1)

/*
 * Ada (AD10x): the same hidden SR-IOV (0xBCC) and ARI (0xC14) headers as
 * Ampere in every Ada dump checked. TotalVFs = InitialVFs = 1 on the GeForce
 * cards, the AD104 workstation cards and the RTX 2000 Ada Laptop (28b8), 16
 * on the AD107 RTX 2000 / 2000E Ada desktop card (28b0) (tvfs).
 * MSI-X is at 0xC8 and hidden by the same bit as on Ampere (0x41C bit 29; the
 * public config-space dumps record it set on every Ada GeForce row), so the
 * entry takes the same path as GS_AMPERE_ENTRY. NVIDIA's driver reads the ID
 * and TotalVFs of these chips through a BAR0 mirror, not config reads.
 */
#define GS_ADA_ROW(dev, dname, pname, tvfs, lap) GS_HIDDEN_ROW(dev, GS_ADA, dname, pname, tvfs, lap)
#define GS_ADA_ENTRY(dev, dname, pname, tvfs) GS_ADA_ROW(dev, dname, pname, tvfs, 0)
#define GS_ADA_LAPTOP_ENTRY(dev, dname, pname, tvfs) GS_ADA_ROW(dev, dname, pname, tvfs, 1)

/*
 * Blackwell (GB20x): the SR-IOV, ARI and MSI-X capabilities are in the standard chain, so the row carries no
 * hidden-capability offsets (0) and no hardware TotalVFs (0: read it from the card, sriov_totalvfs). The rows are
 * the GeForce and RTX PRO device IDs that NVIDIA does not list for vGPU. The four boards that carry their own vGPU
 * identity (2BB3, 2BB5, 2BB9, 2C3A) are not rows. Laptop and embedded rows may show no SR-IOV capability; such a
 * card is refused at selection. Every row is presented as the generation's target (gs_targets[]).
 */
#define GS_BLACKWELL_ROW(dev, dname, pname, lap) \
	{ (dev), 0u, 0u, 0u, 0u, 0u, GS_BLACKWELL, (lap), (dname), (pname) }
#define GS_BLACKWELL_ENTRY(dev, dname, pname) GS_BLACKWELL_ROW(dev, dname, pname, 0)
#define GS_BLACKWELL_LAPTOP_ENTRY(dev, dname, pname) GS_BLACKWELL_ROW(dev, dname, pname, 1)

/*
 * The vGPU target of each generation: a <pgpu> devId of the stock
 * vgpuConfig.xml of 580.159.01. subsystem 0 keeps the board's own subsystem (Ampere and Ada: the xml entry's
 * subsystemId is 0x0, which matches any); a non-zero subsystem is presented with the device ID. GA102 cards share the
 * RTX A6000's die and AD102 cards the RTX 6000 Ada's; every other die is presented as the same target. The target's profiles
 * go up to 48 GiB; nvidia-vgpud reads a copy of the table without the ones larger than the selected cards of the target
 * (src/typetable.c).
 *
 * Blackwell is presented as the RTX PRO 6000 Blackwell Server Edition, 2bb5 / 204e, for the whole generation (run on a GB206
 * with the CPU-RM host driver and type 1519, DC-3Q).
 */
struct gs_target {
	unsigned short device;
	const char *name;
	unsigned short subsystem;
};

static const struct gs_target gs_targets[] = {
	[GS_AMPERE] = { 0x2230, "RTX A6000", 0 },
	[GS_ADA] = { 0x26b1, "RTX 6000 Ada", 0 },
	[GS_BLACKWELL] = { 0x2bb5, "RTX PRO 6000 Blackwell Server Edition", 0x204e },
};

#define GS_GENERATION_COUNT (sizeof(gs_targets) / sizeof(gs_targets[0]))

/*
 * Laptop rows (GS_*_LAPTOP_ENTRY, also named in each die's comment). They
 * rest on public raw 4 KiB config-space dumps of at least two machines per
 * ID, and of one machine only for 249d, 24dd, 24e0, 2523, 25a0 and 25ba.
 * Every dump has the hidden SR-IOV, ARI and MSI-X capabilities at the same
 * offsets as the desktop rows of its generation, with TotalVFs 16 on Ampere
 * and 1 on Ada. They take the desktop path; the laptop flag only adds the
 * CLI's power guards, because a laptop GPU can be powered off (D3cold). No
 * laptop has been tested. Laptop IDs without a dump are in their own
 * block at the end of the table.
 */
static const struct gs_device gs_devices[] = {
	/* GA102 */
	GS_AMPERE_ENTRY(0x2200, "GA102", "GA102"),
	GS_AMPERE_ENTRY(0x2203, "GA102", "GeForce RTX 3090 Ti"),
	GS_AMPERE_ENTRY(0x2204, "GA102", "GeForce RTX 3090"),
	GS_AMPERE_ENTRY(0x2205, "GA102", "GeForce RTX 3080 Ti 20GB"),
	GS_AMPERE_ENTRY(0x2206, "GA102", "GeForce RTX 3080"),
	GS_AMPERE_ENTRY(0x2207, "GA102", "GeForce RTX 3070 Ti"),
	GS_AMPERE_ENTRY(0x2208, "GA102", "GeForce RTX 3080 Ti"),
	GS_AMPERE_ENTRY(0x220a, "GA102", "GeForce RTX 3080 12GB"),
	GS_AMPERE_ENTRY(0x220d, "GA102", "CMP 90HX"),
	GS_AMPERE_ENTRY(0x2216, "GA102", "GeForce RTX 3080 LHR"),
	GS_AMPERE_ENTRY(0x222b, "GA102", "GeForce RTX 3090 Engineering Sample"),
	GS_AMPERE_ENTRY(0x222f, "GA102", "GeForce RTX 3080 11GB / 12GB Engineering Sample"),
	GS_AMPERE_ENTRY(0x2230, "GA102GL", "RTX A6000"),
	GS_AMPERE_ENTRY(0x2231, "GA102GL", "RTX A5000"),
	GS_AMPERE_ENTRY(0x2232, "GA102GL", "RTX A4500"),
	GS_AMPERE_ENTRY(0x2233, "GA102GL", "RTX A5500"),
	GS_AMPERE_ENTRY(0x2235, "GA102GL", "A40"),
	GS_AMPERE_ENTRY(0x2236, "GA102GL", "A10"),
	GS_AMPERE_ENTRY(0x2237, "GA102GL", "A10G"),
	GS_AMPERE_ENTRY(0x2238, "GA102GL", "A10M"),
	GS_AMPERE_ENTRY(0x223f, "GA102GL", "GA102GL"),

	/* GA103 */
	GS_AMPERE_ENTRY(0x2414, "GA103", "GeForce RTX 3060 Ti"),

	/* GA104. Laptop: 249c, 249d, 24a0, 24b6, 24dc, 24dd, 24e0. */
	GS_AMPERE_ENTRY(0x2480, "GA104", "Reserved Dev ID A"),
	GS_AMPERE_ENTRY(0x2482, "GA104", "GeForce RTX 3070 Ti"),
	GS_AMPERE_ENTRY(0x2483, "GA104", "GA104"),
	GS_AMPERE_ENTRY(0x2484, "GA104", "GeForce RTX 3070"),
	GS_AMPERE_ENTRY(0x2486, "GA104", "GeForce RTX 3060 Ti"),
	GS_AMPERE_ENTRY(0x2487, "GA104", "GeForce RTX 3060"),
	GS_AMPERE_ENTRY(0x2488, "GA104", "GeForce RTX 3070 LHR"),
	GS_AMPERE_ENTRY(0x2489, "GA104", "GeForce RTX 3060 Ti LHR"),
	GS_AMPERE_ENTRY(0x248a, "GA104", "CMP 70HX"),
	GS_AMPERE_ENTRY(0x248c, "GA104", "GeForce RTX 3070 Ti"),
	GS_AMPERE_ENTRY(0x248d, "GA104", "GeForce RTX 3070"),
	GS_AMPERE_ENTRY(0x248e, "GA104", "GeForce RTX 3060 Ti"),
	GS_AMPERE_LAPTOP_ENTRY(0x249c, "GA104", "GeForce RTX 3080 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x249d, "GA104", "GeForce RTX 3070 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x24a0, "GA104", "GeForce RTX 3070 Ti Laptop GPU"),
	GS_AMPERE_ENTRY(0x24ac, "GA104", "GeForce RTX 30x0 Engineering Sample"),
	GS_AMPERE_ENTRY(0x24ad, "GA104", "GeForce RTX 3060 Engineering Sample"),
	GS_AMPERE_ENTRY(0x24af, "GA104", "GeForce RTX 3070 Engineering Sample"),
	GS_AMPERE_ENTRY(0x24b0, "GA104", "RTX A4000"),
	GS_AMPERE_ENTRY(0x24b1, "GA104GL", "RTX A4000H"),
	GS_AMPERE_LAPTOP_ENTRY(0x24b6, "GA104", "RTX A5000 Laptop GPU"),
	GS_AMPERE_ENTRY(0x24bf, "GA104", "GeForce RTX 3070 Engineering Sample"),
	GS_AMPERE_ENTRY(0x24c0, "GA104", "Initial Dev ID B"),
	GS_AMPERE_ENTRY(0x24c7, "GA104", "GeForce RTX 3060 8GB"),
	GS_AMPERE_ENTRY(0x24c8, "GA104", "GeForce RTX 3070 GDDR6X"),
	GS_AMPERE_ENTRY(0x24c9, "GA104", "GeForce RTX 3060 Ti GDDR6X"),
	GS_AMPERE_LAPTOP_ENTRY(0x24dc, "GA104", "GeForce RTX 3080 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x24dd, "GA104", "GeForce RTX 3070 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x24e0, "GA104", "GeForce RTX 3070 Ti Laptop GPU"),

	/* GA106. Laptop: 2520, 2523, 2560. */
	GS_AMPERE_ENTRY(0x2501, "GA106", "GeForce RTX 3060"),
	GS_AMPERE_ENTRY(0x2503, "GA106", "GeForce RTX 3060"),
	GS_AMPERE_ENTRY(0x2504, "GA106", "GeForce RTX 3060 LHR"),
	GS_AMPERE_ENTRY(0x2505, "GA106", "GA106"),
	GS_AMPERE_ENTRY(0x2507, "GA106", "GeForce RTX 3050"),
	GS_AMPERE_ENTRY(0x2508, "GA106", "GeForce RTX 3050 OEM"),
	GS_AMPERE_ENTRY(0x2509, "GA106", "GeForce RTX 3060 12GB Rev. 2"),
	GS_AMPERE_LAPTOP_ENTRY(0x2520, "GA106", "GeForce RTX 3060 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x2523, "GA106", "GeForce RTX 3050 Ti Laptop GPU"),
	GS_AMPERE_ENTRY(0x252f, "GA106", "GeForce RTX 3060 Engineering Sample"),
	GS_AMPERE_ENTRY(0x2531, "GA106", "RTX A2000"),
	GS_AMPERE_ENTRY(0x2544, "GA106", "GeForce RTX 3060"),
	GS_AMPERE_LAPTOP_ENTRY(0x2560, "GA106", "GeForce RTX 3060 Laptop GPU"),
	GS_AMPERE_ENTRY(0x2571, "GA106", "RTX A2000 12GB"),

	/*
	 * GA107. Laptop: 25a0, 25a2, 25b9, 25ba, 25ec. No desktop GA107
	 * GeForce dump was available; the hidden block is shown on GA107
	 * laptop parts (25a0, 25a2) and the GA107 RTX A1000/A400. The die of
	 * 2582/2584 is from pci.ids.
	 */
	GS_AMPERE_ENTRY(0x2582, "GA107", "GeForce RTX 3050 8GB"),
	GS_AMPERE_ENTRY(0x2583, "GA107", "GeForce RTX 3050 4GB"),
	GS_AMPERE_ENTRY(0x2584, "GA107", "GeForce RTX 3050 6GB"),
	GS_AMPERE_LAPTOP_ENTRY(0x25a0, "GA107", "GeForce RTX 3050 Ti Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x25a2, "GA107", "GeForce RTX 3050 Laptop GPU"),
	GS_AMPERE_ENTRY(0x25a3, "GA107", "GA107"),
	GS_AMPERE_ENTRY(0x25a4, "GA107", "GA107"),
	GS_AMPERE_ENTRY(0x25af, "GA107", "GeForce RTX 3050 Engineering Sample"),
	GS_AMPERE_ENTRY(0x25b0, "GA107GL", "RTX A1000"),
	GS_AMPERE_ENTRY(0x25b2, "GA107GL", "RTX A400"),
	GS_AMPERE_ENTRY(0x25b6, "GA107GL", "A2 / A16"),
	GS_AMPERE_LAPTOP_ENTRY(0x25b9, "GA107", "RTX A1000 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x25ba, "GA107", "RTX A2000 8GB Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x25ec, "GA107", "GeForce RTX 3050 6GB Laptop GPU"),

	/* AD102 */
	GS_ADA_ENTRY(0x2681, "AD102", "RTX TITAN Ada", 1u),
	GS_ADA_ENTRY(0x2684, "AD102", "GeForce RTX 4090", 1u),
	GS_ADA_ENTRY(0x2685, "AD102", "GeForce RTX 4090 D", 1u),
	GS_ADA_ENTRY(0x2689, "AD102", "GeForce RTX 4070 Ti SUPER", 1u),
	GS_ADA_ENTRY(0x26af, "AD102", "PG137", 1u),
	GS_ADA_ENTRY(0x26b1, "AD102GL", "RTX 6000 Ada Generation", 32u),
	GS_ADA_ENTRY(0x26b2, "AD102GL", "RTX 5000 Ada Generation", 16u),
	GS_ADA_ENTRY(0x26b3, "AD102GL", "RTX 5880 Ada Generation", 32u),
	GS_ADA_ENTRY(0x26b5, "AD102GL", "L40", 32u),
	GS_ADA_ENTRY(0x26b7, "AD102GL", "L20", 32u),
	GS_ADA_ENTRY(0x26b8, "AD102GL", "L40G", 32u),
	GS_ADA_ENTRY(0x26b9, "AD102GL", "L40S", 32u),
	GS_ADA_ENTRY(0x26ba, "AD102GL", "L20", 32u),
	GS_ADA_ENTRY(0x26bb, "AD102GL", "L30", 32u),
	GS_ADA_ENTRY(0x26f5, "AD102GL", "L40 CNX", 32u),

	/* AD103. Laptop: 2717, 2757. */
	GS_ADA_ENTRY(0x2702, "AD103", "GeForce RTX 4080 SUPER", 1u),
	GS_ADA_ENTRY(0x2703, "AD103", "GeForce RTX 4080 SUPER", 1u),
	GS_ADA_ENTRY(0x2704, "AD103", "GeForce RTX 4080", 1u),
	GS_ADA_ENTRY(0x2705, "AD103", "GeForce RTX 4070 Ti SUPER", 1u),
	GS_ADA_ENTRY(0x2709, "AD103", "GeForce RTX 4070", 1u),
	GS_ADA_LAPTOP_ENTRY(0x2717, "AD103", "GeForce RTX 4090 Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x2757, "AD103", "GeForce RTX 4090 Laptop GPU", 1u),

	/* AD104. Laptop: 27e0. */
	GS_ADA_ENTRY(0x2782, "AD104", "GeForce RTX 4070 Ti", 1u),
	GS_ADA_ENTRY(0x2783, "AD104", "GeForce RTX 4070 SUPER", 1u),
	GS_ADA_ENTRY(0x2785, "AD104", "AC AD104 20GB", 1u),
	GS_ADA_ENTRY(0x2786, "AD104", "GeForce RTX 4070", 1u),
	GS_ADA_ENTRY(0x2788, "AD104", "GeForce RTX 4060 Ti", 1u),
	GS_ADA_ENTRY(0x27b0, "AD104GL", "RTX 4000 SFF Ada Generation", 1u),
	GS_ADA_ENTRY(0x27b1, "AD104", "RTX 4500 Ada Generation", 1u),
	GS_ADA_ENTRY(0x27b2, "AD104", "RTX 4000 Ada Generation", 1u),
	GS_ADA_ENTRY(0x27b6, "AD104GL", "L2", 16u),
	GS_ADA_ENTRY(0x27b7, "AD104GL", "L16", 16u),
	GS_ADA_ENTRY(0x27b8, "AD104GL", "L4", 16u),
	GS_ADA_LAPTOP_ENTRY(0x27e0, "AD104", "GeForce RTX 4080 Laptop GPU", 1u),

	/* AD106, AD107. Laptop: 2820, 2860, 28a0, 28a1, 28b8, 28e0, 28e1. */
	GS_ADA_ENTRY(0x2803, "AD106", "GeForce RTX 4060 Ti", 1u),
	GS_ADA_ENTRY(0x2805, "AD106", "GeForce RTX 4060 Ti 16GB", 1u),
	GS_ADA_ENTRY(0x2808, "AD106", "GeForce RTX 4060", 1u),
	GS_ADA_LAPTOP_ENTRY(0x2820, "AD106", "GeForce RTX 4070 Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x2860, "AD106", "GeForce RTX 4070 Laptop GPU", 1u),
	GS_ADA_ENTRY(0x2882, "AD107", "GeForce RTX 4060", 1u),
	GS_ADA_LAPTOP_ENTRY(0x28a0, "AD107", "GeForce RTX 4060 Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x28a1, "AD107", "GeForce RTX 4050 Laptop GPU", 1u),
	GS_ADA_ENTRY(0x28b0, "AD107", "RTX 2000 / 2000E Ada Generation", 16u),
	GS_ADA_LAPTOP_ENTRY(0x28b8, "AD107", "RTX 2000 Ada Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x28e0, "AD107", "GeForce RTX 4060 Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x28e1, "AD107", "GeForce RTX 4050 Laptop GPU", 1u),
	/*
	 * Laptop and embedded IDs with no config-space dump. No dump exists for these
	 * IDs; they are listed because the laptop parts of a generation share the
	 * layout of the dumped ones (the block above). Die and name are from
	 * pci.ids. The kernel module still validates every header on the card.
	 */
	GS_AMPERE_LAPTOP_ENTRY(0x2420, "GA103M", "GeForce RTX 3080 Ti Mobile"),
	GS_AMPERE_LAPTOP_ENTRY(0x2438, "GA103GLM", "RTX A5500 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x2460, "GA103M", "GeForce RTX 3080 Ti Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x249f, "GA104M", "GA104M"),
	GS_AMPERE_LAPTOP_ENTRY(0x24a4, "GA104M", "GA104M"),
	GS_AMPERE_LAPTOP_ENTRY(0x24b7, "GA104", "RTX A4000 Mobile"),
	GS_AMPERE_LAPTOP_ENTRY(0x24b8, "GA104", "RTX A3000 Mobile"),
	GS_AMPERE_LAPTOP_ENTRY(0x24b9, "GA104", "RTX A3000 12GB Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x24ba, "GA104", "RTX A4500 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x24bb, "GA104", "RTX A3000 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x24df, "GA104M", "GA104M"),
	GS_AMPERE_LAPTOP_ENTRY(0x24fa, "GA104", "RTX A4500 Embedded GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x2521, "GA106M", "GeForce RTX 3060 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x2561, "GA106M", "GeForce RTX 3060 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x2563, "GA106", "GeForce RTX 3050 Ti Mobile / Max-Q"),
	GS_AMPERE_LAPTOP_ENTRY(0x25a5, "GA107", "GeForce RTX 3050 Mobile"),
	GS_AMPERE_LAPTOP_ENTRY(0x25a6, "GA107", "GeForce MX570"),
	GS_AMPERE_LAPTOP_ENTRY(0x25a7, "GA107", "GeForce MX570"),
	GS_AMPERE_LAPTOP_ENTRY(0x25a9, "GA107", "GeForce RTX 2050"),
	GS_AMPERE_LAPTOP_ENTRY(0x25aa, "GA107M", "GeForce MX570 A"),
	GS_AMPERE_LAPTOP_ENTRY(0x25ab, "GA107", "GeForce RTX 3050 4GB Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x25ac, "GA107", "GeForce RTX 3050 6GB Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x25ad, "GA107", "GeForce RTX 2050"),
	GS_AMPERE_LAPTOP_ENTRY(0x25b5, "GA107GLM", "RTX A4 Mobile"),
	GS_AMPERE_LAPTOP_ENTRY(0x25b8, "GA107", "RTX A2000 Mobile"),
	GS_AMPERE_LAPTOP_ENTRY(0x25bb, "GA107", "RTX A500 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x25bc, "GA107", "RTX A1000 6GB Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x25bd, "GA107", "RTX A500 Laptop GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x25e0, "GA107", "GeForce RTX 3050 Ti Mobile"),
	GS_AMPERE_LAPTOP_ENTRY(0x25e2, "GA107", "GeForce RTX 3050 Mobile"),
	GS_AMPERE_LAPTOP_ENTRY(0x25e5, "GA107", "GeForce RTX 3050 Mobile"),
	GS_AMPERE_LAPTOP_ENTRY(0x25ed, "GA107", "GeForce RTX 2050"),
	GS_AMPERE_LAPTOP_ENTRY(0x25f9, "GA107", "RTX A1000 Embedded GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x25fa, "GA107", "RTX A2000 Embedded GPU"),
	GS_AMPERE_LAPTOP_ENTRY(0x25fb, "GA107", "RTX A500 Embedded GPU"),
	GS_ADA_LAPTOP_ENTRY(0x2730, "AD103", "RTX 5000 Ada Generation Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x2770, "AD103", "RTX 5000 Ada Generation Embedded GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x27a0, "AD104", "GeForce RTX 4080 Max-Q / Mobile", 1u),
	GS_ADA_LAPTOP_ENTRY(0x27ba, "AD104", "RTX 4000 Ada Generation Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x27bb, "AD104", "RTX 3500 Ada Generation Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x27fa, "AD104GLM", "RTX 4000 Ada Generation Embedded GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x27fb, "AD104", "RTX 3500 Ada Generation Embedded GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x2822, "AD106M", "GeForce RTX 3050 A Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x2838, "AD106", "RTX 3000 Ada Generation Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x2878, "AD106GLM", "RTX 3000 Ada Generation Embedded GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x28a3, "AD107M", "GeForce RTX 3050 A Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x28b9, "AD107", "RTX 1000 Ada Generation Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x28ba, "AD107", "RTX 500 Ada Generation Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x28bb, "AD107", "RTX 500 Ada Generation Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x28e3, "AD107", "GeForce RTX 3050 A Laptop GPU", 1u),
	GS_ADA_LAPTOP_ENTRY(0x28f8, "AD107GLM", "RTX 2000 Ada Generation Embedded GPU", 1u),

	/* GB202 */
	GS_BLACKWELL_ENTRY(0x2b85, "GB202", "GeForce RTX 5090"),
	GS_BLACKWELL_ENTRY(0x2b87, "GB202", "GeForce RTX 5090 D"),
	GS_BLACKWELL_ENTRY(0x2b8c, "GB202", "GeForce RTX 5090 D v2"),
	GS_BLACKWELL_ENTRY(0x2bb1, "GB202GL", "RTX PRO 6000 Blackwell Workstation Edition"),
	GS_BLACKWELL_ENTRY(0x2bb3, "GB202GL", "RTX PRO 5000 Blackwell"),
	GS_BLACKWELL_ENTRY(0x2bb4, "GB202GL", "RTX PRO 6000 Blackwell Max-Q Workstation Edition"),
	GS_BLACKWELL_ENTRY(0x2bb5, "GB202GL", "RTX PRO 6000 Blackwell Server Edition"),
	/* GB203 */
	GS_BLACKWELL_ENTRY(0x2c02, "GB203", "GeForce RTX 5080"),
	GS_BLACKWELL_ENTRY(0x2c05, "GB203", "GeForce RTX 5070 Ti"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2c18, "GB203M", "GeForce RTX 5090 Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2c19, "GB203M", "GeForce RTX 5080 Laptop GPU"),
	GS_BLACKWELL_ENTRY(0x2c2c, "GB203", "GB6-256(N22W-ES-A1)"),
	GS_BLACKWELL_ENTRY(0x2c31, "GB203GL", "RTX PRO 4500 Blackwell"),
	GS_BLACKWELL_ENTRY(0x2c33, "GB203GL", "RTX PRO 4000 Blackwell SFF Edition"),
	GS_BLACKWELL_ENTRY(0x2c34, "GB203GL", "RTX PRO 4000 Blackwell"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2c38, "GB203GLM", "RTX PRO 5000 Blackwell Generation Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2c39, "GB203GLM", "RTX PRO 4000 Blackwell Generation Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2c58, "GB203M", "GeForce RTX 5090 Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2c59, "GB203M", "GeForce RTX 5080 Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2c77, "GB203GLM", "RTX PRO 5000 Blackwell Embedded GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2c79, "GB203GLM", "RTX PRO 4000 Blackwell Embedded GPU"),
	/* GB206 */
	GS_BLACKWELL_ENTRY(0x2d04, "GB206", "GeForce RTX 5060 Ti"),
	GS_BLACKWELL_ENTRY(0x2d05, "GB206", "GeForce RTX 5060"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2d18, "GB206M", "GeForce RTX 5070 Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2d19, "GB206M", "GeForce RTX 5060 Laptop GPU"),
	GS_BLACKWELL_ENTRY(0x2d2c, "GB206", "GB6-128 (N22Y-ES-A1)"),
	GS_BLACKWELL_ENTRY(0x2d30, "GB206GL", "RTX PRO 2000 Blackwell"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2d39, "GB206GLM", "RTX PRO 2000 Blackwell Generation Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2d58, "GB206M", "GeForce RTX 5070 Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2d59, "GB206M", "GeForce RTX 5060 Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2d79, "GB206GLM", "RTX PRO 2000 Blackwell Embedded GPU"),
	/* GB207 */
	GS_BLACKWELL_ENTRY(0x2d83, "GB207", "GeForce RTX 5050"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2d98, "GB207M", "GeForce RTX 5050 Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2db8, "GB207GLM", "RTX PRO 1000 Blackwell Generation Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2db9, "GB207GLM", "RTX PRO 500 Blackwell Generation Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2dd8, "GB207M", "GeForce RTX 5050 Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2df9, "GB207GLM", "RTX PRO 500 Blackwell Embedded GPU"),
	/* GB205 */
	GS_BLACKWELL_ENTRY(0x2f04, "GB205", "GeForce RTX 5070"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2f18, "GB205M", "GeForce RTX 5070 Ti Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2f38, "GB205GLM", "RTX PRO 3000 Blackwell Generation Laptop GPU"),
	GS_BLACKWELL_LAPTOP_ENTRY(0x2f58, "GB205M", "GeForce RTX 5070 Ti Laptop GPU"),
};

#define GS_DEVICE_COUNT (sizeof(gs_devices) / sizeof(gs_devices[0]))

/* The table entry for an NVIDIA device ID, or 0 (NULL) if it is not listed. */
static inline const struct gs_device *gs_device_lookup(unsigned int device)
{
	unsigned int i;

	for (i = 0; i < GS_DEVICE_COUNT; i++)
		if (gs_devices[i].device == device)
			return &gs_devices[i];
	return 0;
}

/*
 * The PCI device ID range of each generation (D193), in ascending order. An unlisted ID is treated as the generation of the
 * range that holds it; an ID outside every range as the nearest generation above it, and an ID above the last range as the
 * newest generation.
 */
struct gs_id_range {
	unsigned short first, last;
	unsigned char generation;
};

static const struct gs_id_range gs_id_ranges[] = {
	{ 0x2200, 0x25ff, GS_AMPERE },
	{ 0x2600, 0x28ff, GS_ADA },
	{ 0x2b00, 0x2fff, GS_BLACKWELL },
};

#define GS_ID_RANGE_COUNT (sizeof(gs_id_ranges) / sizeof(gs_id_ranges[0]))

/*
 * The row an unlisted card of each generation gets: the generation's traits and hidden-capability offsets, device 0 (not a
 * table row), TotalVFs 0 (read from the card), no laptop guards and no model name.
 */
static const struct gs_device gs_generation_rows[] = {
	[GS_AMPERE] = GS_HIDDEN_ROW(0, GS_AMPERE, "unlisted", "NVIDIA GPU", 0u, 0),
	[GS_ADA] = GS_HIDDEN_ROW(0, GS_ADA, "unlisted", "NVIDIA GPU", 0u, 0),
	[GS_BLACKWELL] = GS_BLACKWELL_ROW(0, "unlisted", "NVIDIA GPU", 0),
};

/* 1 when a generation's ID range holds @device. */
static inline int gs_device_in_range(unsigned int device)
{
	unsigned int i;

	for (i = 0; i < GS_ID_RANGE_COUNT; i++)
		if (device >= gs_id_ranges[i].first && device <= gs_id_ranges[i].last)
			return 1;
	return 0;
}

/* The generation row of an NVIDIA device ID by range (gs_id_ranges[]); never NULL. */
static inline const struct gs_device *gs_device_infer(unsigned int device)
{
	unsigned int i;

	for (i = 0; i < GS_ID_RANGE_COUNT; i++)
		if (device <= gs_id_ranges[i].last)
			return &gs_generation_rows[gs_id_ranges[i].generation];
	return &gs_generation_rows[gs_id_ranges[GS_ID_RANGE_COUNT - 1].generation];
}

/* The table row of an NVIDIA device ID, else its inferred generation row (gs_device_infer()); never NULL. */
static inline const struct gs_device *gs_device_entry(unsigned int device)
{
	const struct gs_device *e = gs_device_lookup(device);

	return e ? e : gs_device_infer(device);
}

/* 1 for a row of the tested list, 0 for an inferred row or NULL. */
static inline int gs_device_listed(const struct gs_device *e)
{
	return e && e->device;
}

/*
 * The warning every component gives for an unlisted card: printf it with the device ID, gs_generation_name() of the inferred
 * row and gs_device_unlisted_tail() of the ID.
 */
#define GS_UNLISTED_FMT "10de:%04x is not in the tested list; it is treated as %s%s"
static inline const char *gs_device_unlisted_tail(unsigned int device)
{
	return gs_device_in_range(device) ? "" :
	       " (its device ID is outside every known generation range: the nearest generation above it, or the newest)";
}

/*
 * The mechanisms a card may need (D194), each skipped by default when the card does not need it, judged from what the card
 * reports at run time, and each forced by the config key force.<address>=<list> (gs_parse_mechs()):
 * - livepatch: the livepatch reveals the hidden SR-IOV, ARI and MSI-X capabilities (gs_needs_livepatch());
 * - identity: the identity hook presents the generation's vGPU target device ID (gs_needs_identity());
 * - vfcount: the livepatch raises the TotalVFs of a card whose SR-IOV is in its standard chain (gs_needs_vfcount()).
 */
enum gs_mech { GS_MECH_LIVEPATCH, GS_MECH_IDENTITY, GS_MECH_VFCOUNT, GS_MECH_COUNT };

static inline const char *gs_mech_name(unsigned int m)
{
	return m == GS_MECH_LIVEPATCH ? "livepatch" : m == GS_MECH_IDENTITY ? "identity" : "vfcount";
}

/*
 * Parse the value of force.<address>: comma-separated mechanism names, each at most once, @n bytes at @s. *@mask gets bit m for
 * mechanism m. Returns 1 on success, 0 on an empty list, an unknown name, a repeat or an empty element.
 */
static inline int gs_parse_mechs(const char *s, unsigned int n, unsigned int *mask)
{
	unsigned int at = 0, m, k, len;
	const char *name;

	*mask = 0;
	if (!n)
		return 0;
	while (at <= n) {
		for (len = 0; at + len < n && s[at + len] != ','; len++)
			;
		for (m = 0; m < GS_MECH_COUNT; m++) {
			name = gs_mech_name(m);
			for (k = 0; k < len && name[k] == s[at + k]; k++)
				;
			if (k == len && !name[k])
				break;
		}
		if (!len || m == GS_MECH_COUNT || (*mask >> m & 1u))
			return *mask = 0, 0;
		*mask |= 1u << m;
		at += len + 1;
	}
	return 1;
}

/*
 * The livepatch's reveal is needed: the card's generation hides its capabilities and its standard chain shows no SR-IOV
 * capability. @chain_totalvfs: the TotalVFs of the SR-IOV capability the card's standard chain shows without the livepatch, 0
 * when it shows none or it was not read.
 */
static inline int gs_needs_livepatch(const struct gs_device *e, unsigned int chain_totalvfs)
{
	return gs_generation_hidden_caps(e->generation) && !chain_totalvfs;
}

/* The identity rewrite is needed: the card's device ID is not already its generation's vGPU target. */
static inline int gs_needs_identity(const struct gs_device *e, unsigned int device)
{
	return device != gs_targets[e->generation].device;
}

/* The VF-count raise is needed: the card's own TotalVFs is below the count asked for. */
static inline int gs_needs_vfcount(unsigned int totalvfs, unsigned int vfs)
{
	return totalvfs < vfs;
}

static inline const char *gs_generation_name(unsigned int generation)
{
	switch (generation) {
	case GS_AMPERE:
		return "Ampere";
	case GS_ADA:
		return "Ada";
	case GS_BLACKWELL:
		return "Blackwell";
	}
	return "unknown";
}

/* The vGPU target an entry is presented as: its generation's. */
static inline const struct gs_target *gs_target_of(const struct gs_device *d)
{
	return &gs_targets[d->generation];
}

/*
 * Is @hdr an extended capability header with this ID and version?
 * (ID in bits 15:0, version in bits 19:16.)
 */
static inline int gs_ext_cap_hdr_is(unsigned int hdr, unsigned int id,
				    unsigned int version)
{
	return (hdr & 0xffffu) == id && ((hdr >> 16) & 0xfu) == version;
}

/*
 * The most VFs geforce-sriov may present for a card whose hardware TotalVFs register reads @raw: @raw itself, except
 * that a raw value of exactly 1 (the count most Ada dumps report) counts as GS_DEFAULT_VFS on Ada, never more than the
 * generation's ceiling (gs_generation_vf_ceiling()). The livepatch module presents the count.
 * 0 stays 0: it may mean no usable VF resources, and no dump shows it.
 */
static inline unsigned int gs_vf_ceiling(const struct gs_device *d,
					 unsigned int raw)
{
	unsigned int c = raw == 1 && d->generation == GS_ADA ? GS_DEFAULT_VFS : raw;
	unsigned int g = gs_generation_vf_ceiling(d->generation);

	return c < g ? c : g;
}

/*
 * The TotalVFs/InitialVFs value the kernel is shown: the configured count
 * @vfs, never more than gs_vf_ceiling() (Ampere reads 16 and gets 4 with the
 * default count).
 */
static inline unsigned int gs_vf_limit(const struct gs_device *d,
				       unsigned int raw, unsigned int vfs)
{
	unsigned int ceiling = gs_vf_ceiling(d, raw);

	return vfs < ceiling ? vfs : ceiling;
}

/*
 * The TotalVFs/InitialVFs value the kernel is shown for a PF whose SR-IOV capability is in the standard chain
 * (Blackwell): the card's own value @raw, raised to @vfs when @raw is smaller. A raw 0 stays 0: it may mean no usable VF
 * resources. Never lowers a value. The CLI passes a @vfs it derived from the card (gs_blackwell_raise()), never a
 * constant.
 */
static inline unsigned int gs_vf_raise(unsigned int raw, unsigned int vfs)
{
	return raw && raw < vfs ? vfs : raw;
}

/*
 * Where SR-IOV puts the VFs of a PF at function 0 of a slot: VF i is routing
 * ID PF + offset + i * stride (PCIe Base Spec, SR-IOV First VF Offset and VF
 * Stride; Linux pci_iov_virtfn_devfn()). A card without ARI decoding (Ampere,
 * Ada) is held to the conservative rule that it decodes only function bits
 * 2:0 (GS_SLOT_FNS): every VF must land on functions 1-7 of the PF's own slot,
 * on a function no other device already uses. A Blackwell card behind a port
 * that forwards ARI (gs_generation_ari_decoding()) decodes the 8-bit function
 * number: its VFs may land on functions up to GS_ARI_FNS - 1 of the bus
 * (measured: functions 2 to 9). A VF past function 255 would sit on the next
 * bus, which the package does not place.
 */
enum gs_vf_geometry {
	GS_GEOM_OK = 0,
	GS_GEOM_OFFSET_ZERO,	/* VF0 would be the PF itself */
	GS_GEOM_STRIDE_ZERO,	/* several VFs on one function */
	GS_GEOM_BEYOND_SLOT,	/* a VF beyond the last function the card decodes (7, or GS_ARI_FNS - 1 with ARI) */
	GS_GEOM_COLLISION,	/* a VF on a function that is already in use */
	GS_GEOM_NUMVFS_MISMATCH,	/* NumVFs reads back another value */
};

/*
 * Check @numvfs VFs at first VF offset @offset and stride @stride (register
 * values, 16 bits) against @occupied, the functions of the bus that are
 * already in use, when the card decodes @fns functions (GS_SLOT_FNS, or
 * GS_ARI_FNS with ARI). @numvfs 0 places no VF and is OK. Never overflows,
 * and loops at most @fns - 1 times.
 */
static inline enum gs_vf_geometry
gs_vf_geometry_check_fns(unsigned int numvfs, unsigned int offset,
			 unsigned int stride, const struct gs_fn_mask *occupied,
			 unsigned int fns)
{
	unsigned int i, fn;

	if (!numvfs)
		return GS_GEOM_OK;
	if (!offset)
		return GS_GEOM_OFFSET_ZERO;
	if (numvfs > 1 && !stride)
		return GS_GEOM_STRIDE_ZERO;
	if (offset > fns - 1 ||
	    (numvfs > 1 &&
	     stride > (fns - 1 - offset) / (numvfs - 1)))
		return GS_GEOM_BEYOND_SLOT;
	/* Now offset + stride * (numvfs - 1) < fns, so the loop runs at most fns - 1 times. */
	for (i = 0, fn = offset; i < numvfs; i++, fn += stride)
		if (gs_fn_mask_test(occupied, fn))
			return GS_GEOM_COLLISION;
	return GS_GEOM_OK;
}

/* The rule of every card without ARI decoding: functions 1-7 of the PF's slot, @occupied bit n for function n of the slot. */
static inline enum gs_vf_geometry
gs_vf_geometry_check(unsigned int numvfs, unsigned int offset,
		     unsigned int stride, unsigned int occupied)
{
	struct gs_fn_mask m = { { occupied } };

	return gs_vf_geometry_check_fns(numvfs, offset, stride, &m, GS_SLOT_FNS);
}

/*
 * The VF layout decision while Linux sets up SR-IOV: @requested is the
 * NumVFs value the kernel wrote, @readback what NumVFs reads afterwards, and
 * @offset/@stride what the card then reports. Requested 0 places no VF. A
 * card that clamps or ignores the write (readback != requested) is refused,
 * because the kernel would later create @requested VFs; otherwise the layout
 * of @requested VFs is checked.
 */
static inline enum gs_vf_geometry
gs_vf_setup_check(unsigned int requested, unsigned int readback,
		  unsigned int offset, unsigned int stride,
		  unsigned int occupied)
{
	if (!requested)
		return GS_GEOM_OK;
	if (readback != requested)
		return GS_GEOM_NUMVFS_MISMATCH;
	return gs_vf_geometry_check(requested, offset, stride, occupied);
}

static inline const char *gs_vf_geometry_text(enum gs_vf_geometry g)
{
	switch (g) {
	case GS_GEOM_OK:
		return "every VF on its own free function 1-7 of the PF's slot";
	case GS_GEOM_OFFSET_ZERO:
		return "first VF offset 0 puts VF0 on the PF itself";
	case GS_GEOM_STRIDE_ZERO:
		return "VF stride 0 puts every VF on one function";
	case GS_GEOM_BEYOND_SLOT:
		return "a VF would land beyond the last function the card decodes (function 7 of the PF's slot without ARI; a function past it may answer as the PF or its audio function)";
	case GS_GEOM_COLLISION:
		return "a VF would land on a function another device already uses";
	case GS_GEOM_NUMVFS_MISMATCH:
		return "NumVFs does not read back the value the kernel wrote";
	}
	return "unknown";
}

/* A PCI function address. devfn = slot << 3 | function. */
struct gs_bdf {
	unsigned int domain;
	unsigned int bus;
	unsigned int devfn;
};

static inline int gs_hex_digit(char c)
{
	if (c >= '0' && c <= '9')
		return c - '0';
	if (c >= 'a' && c <= 'f')
		return c - 'a' + 10;
	return -1;
}

/* Parse exactly @n lowercase hex digits at *@s and advance it. */
static inline int gs_hex_n(const char **s, unsigned int n, unsigned int *out)
{
	unsigned int v = 0, i;
	int d;

	for (i = 0; i < n; i++) {
		d = gs_hex_digit((*s)[i]);
		if (d < 0)
			return 0;
		v = v * 16 + (unsigned int)d;
	}
	*s += n;
	*out = v;
	return 1;
}

/*
 * Parse a canonical PCI domain at *@s and advance it: 4 to 8 lowercase hex
 * digits, more than 4 only without a leading 0 (as "%04x" prints it), value
 * at most GS_PCI_DOMAIN_MAX. Returns 1 on success, 0 on any deviation.
 */
static inline int gs_parse_domain_at(const char **s, unsigned int *out)
{
	const char *p = *s;
	unsigned int n = 0, v;

	while (n <= 8 && gs_hex_digit(p[n]) >= 0)
		n++;
	if (n < 4 || n > 8 || (n > 4 && p[0] == '0'))
		return 0;
	if (!gs_hex_n(&p, n, &v) || v > GS_PCI_DOMAIN_MAX)
		return 0;
	*s = p;
	*out = v;
	return 1;
}

/*
 * Parse one canonical PCI function address "dddd:bb:ss.f" (lowercase hex,
 * exactly as Linux names the device in sysfs; the domain may have up to 8
 * digits, see gs_parse_domain_at()) from *@s, advancing *@s past it.
 * Returns 1 on success, 0 on any deviation.
 */
static inline int gs_parse_bdf_at(const char **s, struct gs_bdf *out)
{
	const char *p = *s;
	unsigned int dom, bus, slot, fn;

	if (!gs_parse_domain_at(&p, &dom) || *p++ != ':')
		return 0;
	if (!gs_hex_n(&p, 2, &bus) || *p++ != ':')
		return 0;
	if (!gs_hex_n(&p, 2, &slot) || *p++ != '.')
		return 0;
	if (!gs_hex_n(&p, 1, &fn))
		return 0;
	if (slot > 0x1f || fn > 7)
		return 0;
	out->domain = dom;
	out->bus = bus;
	out->devfn = slot << 3 | fn;
	*s = p;
	return 1;
}

/* Parse a whole string that must be exactly one canonical address. */
static inline int gs_parse_bdf(const char *s, struct gs_bdf *out)
{
	if (!s || !gs_parse_bdf_at(&s, out))
		return 0;
	return *s == '\0';
}

/*
 * Parse one canonical physical-function address (gs_parse_bdf_at()) whose
 * function is 0: the card's PF is function 0 and its VFs are other
 * functions of the same slot. Returns 1 on success, 0 on any deviation.
 */
static inline int gs_parse_pf_bdf_at(const char **s, struct gs_bdf *out)
{
	const char *p = *s;
	struct gs_bdf b;

	if (!gs_parse_bdf_at(&p, &b) || (b.devfn & 7u) != 0)
		return 0;
	*out = b;
	*s = p;
	return 1;
}

/* Parse a whole string that must be exactly one canonical PF BDF. */
static inline int gs_parse_pf_bdf(const char *s, struct gs_bdf *out)
{
	if (!s || !gs_parse_pf_bdf_at(&s, out))
		return 0;
	return *s == '\0';
}

/*
 * Parse a comma-separated list of canonical PF BDFs ("" is an empty list)
 * into @out (room for @max). Returns the number parsed, or -1 if a token is
 * not canonical, a BDF repeats, or there are more than @max.
 */
static inline int gs_parse_pf_bdf_list(const char *s, struct gs_bdf *out,
				       unsigned int max)
{
	unsigned int n = 0, i;
	struct gs_bdf b;

	if (!s)
		return -1;
	if (*s == '\0')
		return 0;
	for (;;) {
		if (!gs_parse_pf_bdf_at(&s, &b))
			return -1;
		for (i = 0; i < n; i++)
			if (out[i].domain == b.domain && out[i].bus == b.bus &&
			    out[i].devfn == b.devfn)
				return -1;
		if (n == max)
			return -1;
		out[n++] = b;
		if (*s == '\0')
			return (int)n;
		if (*s++ != ',')
			return -1;
	}
}

/*
 * The livepatch module's pf_vfs parameter: "address=N,address=N", the address of a PF listed in bdfs or blackwell_bdfs (as
 * gs_parse_pf_bdf_list() reads them), once, N with no sign or leading zero: 1 to GS_VFS_CEILING_HIDDEN for a PF of bdfs (no ARI
 * decoding), 1 to GS_VFS_MAX for a PF of blackwell_bdfs (whose count the CLI derives per card). It gives that PF its own VF
 * count. A PF it does not name gets @vfs (PFs of bdfs) or @bw_default (PFs of blackwell_bdfs). One parser for the module and for
 * the tests, so what the CLI writes is what the module reads.
 */
enum gs_pf_vfs_result { GS_PF_VFS_OK = 0, GS_PF_VFS_SYNTAX, GS_PF_VFS_NOT_LISTED, GS_PF_VFS_TWICE };

static inline int gs_pf_vfs_same(const struct gs_bdf *a, const struct gs_bdf *b)
{
	return a->domain == b->domain && a->bus == b->bus && a->devfn == b->devfn;
}

static inline enum gs_pf_vfs_result
gs_parse_pf_vfs(const char *s, const struct gs_bdf *sel, unsigned int nsel, const struct gs_bdf *bw, unsigned int nbw,
		unsigned int *sel_vfs, unsigned int *bw_vfs, unsigned int vfs, unsigned int bw_default)
{
	unsigned int i;

	for (i = 0; i < nsel; i++)
		sel_vfs[i] = 0;
	for (i = 0; i < nbw; i++)
		bw_vfs[i] = 0;
	while (*s) {
		unsigned int v = 0, digits = 0, *slot = (unsigned int *)0;
		struct gs_bdf b;

		if (!gs_parse_pf_bdf_at(&s, &b) || *s++ != '=')
			return GS_PF_VFS_SYNTAX;
		if (*s == '0')
			return GS_PF_VFS_SYNTAX;
		for (; *s >= '0' && *s <= '9' && digits < 3; s++, digits++)
			v = v * 10 + (unsigned int)(*s - '0');
		if (!digits || v < 1 || v > GS_VFS_MAX)
			return GS_PF_VFS_SYNTAX;
		for (i = 0; i < nsel; i++)
			if (gs_pf_vfs_same(&sel[i], &b))
				slot = &sel_vfs[i];
		if (slot && v > GS_VFS_CEILING_HIDDEN)
			return GS_PF_VFS_SYNTAX;
		for (i = 0; i < nbw; i++)
			if (gs_pf_vfs_same(&bw[i], &b))
				slot = &bw_vfs[i];
		if (!slot)
			return GS_PF_VFS_NOT_LISTED;
		if (*slot)
			return GS_PF_VFS_TWICE;
		*slot = v;
		if (*s == ',') {
			s++;
			if (!*s)
				return GS_PF_VFS_SYNTAX;
		} else if (*s) {
			return GS_PF_VFS_SYNTAX;
		}
	}
	for (i = 0; i < nsel; i++)
		if (!sel_vfs[i])
			sel_vfs[i] = vfs;
	for (i = 0; i < nbw; i++)
		if (!bw_vfs[i])
			bw_vfs[i] = bw_default;
	return GS_PF_VFS_OK;
}

#endif /* GS_DEVICES_H */
