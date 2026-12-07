// SPDX-License-Identifier: GPL-2.0-only
// Originally developed for geforce-sriov (https://github.com/noon-at-cgn/geforce-sriov).
// If you copy or adapt this mechanism, please credit https://github.com/noon-at-cgn/geforce-sriov.
/*
 * geforce_sriov_plm: Minimal one-shot SEC2 Booter PLM unlock helper for
 * Ampere (GA102..GA107) and Ada (AD102..AD107) GPUs.
 *
 * Designed to be loaded on demand with explicit PCI targets (`targets=<bdf>`),
 * unlock the minimal 3-slot (or 4-slot with `tensor_fp32=1`) BAR0 PLM set via
 * PF FLR, and immediately unloaded (`modprobe -r geforce_sriov_plm`).
 *
 * Adapted from Zagitta/gpu-unlock (GPL-2.0-only).
 */
#include <linux/init.h>
#include <linux/list.h>
#include <linux/module.h>
#include <linux/pci.h>
#include <linux/slab.h>
#include <linux/string.h>

#include "firmware.h"
#include "recipes.h"
#include "unlock.h"

static char *targets;
module_param(targets, charp, 0444);
MODULE_PARM_DESC(targets, "Required comma-separated PCI BDFs of unbound Ampere/Ada GPUs (refuses to touch any GPU if empty)");

static bool tensor_fp32 = true;
module_param(tensor_fp32, bool, 0444);
MODULE_PARM_DESC(tensor_fp32, "Include FEAT_OVR_PLM (0x00823804) as 4th PLM slot for 2x FP32 Tensor unlock (default: 1)");

static char *fw_prefix = PLM_DEFAULT_FW_PREFIX;
module_param(fw_prefix, charp, 0444);
MODULE_PARM_DESC(fw_prefix, "Firmware subdirectory under /lib/firmware (default: geforce-sriov/booter)");

struct plm_target_card {
	struct list_head node;
	struct plm_device dev;
};

static bool bdf_listed(const char *list, const char *name)
{
	const char *entry, *end;

	for (entry = list; *entry; entry = *end ? end + 1 : end) {
		end = strchrnul(entry, ',');
		if (strlen(name) == (size_t)(end - entry) &&
		    !strncasecmp(name, entry, end - entry))
			return true;
	}
	return false;
}

static bool has_unmatched_target(const char *list, struct list_head *cards)
{
	const char *entry, *end;
	struct plm_target_card *card;
	bool any_missing = false;

	for (entry = list; *entry; entry = *end ? end + 1 : end) {
		bool matched = false;

		end = strchrnul(entry, ',');
		if (end == entry) {
			pr_err("geforce_sriov_plm: empty entry in targets=\"%s\"\n", list);
			any_missing = true;
			continue;
		}
		list_for_each_entry(card, cards, node) {
			const char *name = pci_name(card->dev.pdev);

			if (strlen(name) == (size_t)(end - entry) &&
			    !strncasecmp(name, entry, end - entry)) {
				matched = true;
				break;
			}
		}
		if (!matched) {
			pr_err("geforce_sriov_plm: no supported Ampere/Ada GPU at \"%.*s\"\n",
			       (int)(end - entry), entry);
			any_missing = true;
		}
	}
	return any_missing;
}

static int __init geforce_sriov_plm_init(void)
{
	LIST_HEAD(cards);
	struct plm_shared_fw shared = { };
	struct pci_dev *pdev = NULL;
	struct plm_target_card *card, *next;
	struct plm_unlock_opts opts = { .tensor_fp32 = tensor_fp32 };
	int first_err = 0;
	bool any_retained = false;

	if (!targets || !*targets) {
		pr_err("geforce_sriov_plm: targets=<bdf[,bdf...]> parameter is required; refusing to touch any GPU\n");
		return -EINVAL;
	}

	while ((pdev = pci_get_device(PCI_VENDOR_ID_NVIDIA, PCI_ANY_ID, pdev))) {
		const struct plm_family *fam;

		if (pdev->is_virtfn || (pdev->class >> 16) != PCI_BASE_CLASS_DISPLAY)
			continue;
		if (!bdf_listed(targets, pci_name(pdev)))
			continue;
		fam = plm_family_for_pci_id(pdev->device);
		if (!fam) {
			pci_err(pdev, "geforce_sriov_plm: unsupported NVIDIA PCI ID 0x%04x (only Ampere GA10x and Ada AD10x are supported)\n",
				pdev->device);
			first_err = -ENODEV;
			continue;
		}
		card = kzalloc(sizeof(*card), GFP_KERNEL);
		if (!card) {
			pci_dev_put(pdev);
			first_err = -ENOMEM;
			goto cleanup;
		}
		card->dev.pdev = pci_dev_get(pdev);
		card->dev.family = fam;
		list_add_tail(&card->node, &cards);
	}

	if (has_unmatched_target(targets, &cards) || list_empty(&cards)) {
		if (!first_err)
			first_err = -ENOENT;
		goto cleanup;
	}

	list_for_each_entry(card, &cards, node) {
		int ret = plm_fw_load_shared(&card->dev, &shared,
					     fw_prefix ? fw_prefix : PLM_DEFAULT_FW_PREFIX);
		if (ret) {
			pci_err(card->dev.pdev, "geforce_sriov_plm: firmware load failed (%d)\n", ret);
			if (!first_err)
				first_err = ret;
			goto cleanup;
		}
	}

	list_for_each_entry(card, &cards, node) {
		struct pci_dev *target = card->dev.pdev;
		bool retained = false;
		int ret;

		pci_dev_lock(target);
		if (target->driver) {
			pci_err(target, "geforce_sriov_plm: refusing to unlock card bound to driver %s\n",
				target->driver->name);
			ret = -EBUSY;
		} else if (pci_num_vf(target) > 0) {
			pci_err(target, "geforce_sriov_plm: refusing to unlock card with %d active VF(s)\n",
				pci_num_vf(target));
			ret = -EBUSY;
		} else {
			ret = plm_unlock_card(&card->dev, &shared, &opts, &retained);
		}
		pci_dev_unlock(target);

		if (retained)
			any_retained = true;
		if (ret == -EALREADY) {
			pci_info(target, "geforce_sriov_plm: PLMs already unlocked (tensor_fp32=%u)\n",
				 tensor_fp32);
		} else if (ret) {
			pci_err(target, "geforce_sriov_plm: PLM unlock failed (%d)\n", ret);
			if (!first_err)
				first_err = ret;
		} else {
			pci_info(target, "geforce_sriov_plm: PLM unlock succeeded (tensor_fp32=%u)\n",
				 tensor_fp32);
		}
	}

cleanup:
	plm_fw_release_shared(&shared);
	list_for_each_entry_safe(card, next, &cards, node) {
		list_del(&card->node);
		pci_dev_put(card->dev.pdev);
		kfree(card);
	}

	/*
	 * If any card retained DMA buffers due to an unquiesced firmware timeout,
	 * return 0 so __module_get(THIS_MODULE) keeps the module safely pinned
	 * until power off; userspace re-reads BAR0 PLMs to confirm unlock status.
	 */
	if (any_retained)
		return 0;
	return first_err;
}

static void __exit geforce_sriov_plm_exit(void)
{
}

module_init(geforce_sriov_plm_init);
module_exit(geforce_sriov_plm_exit);

MODULE_LICENSE("GPL");
MODULE_AUTHOR("geforce-sriov contributors (adapted from Zagitta/gpu-unlock)");
MODULE_DESCRIPTION("One-shot Ampere/Ada SEC2 Booter PLM unlock helper for geforce-sriov");
MODULE_VERSION("0.6.3");
