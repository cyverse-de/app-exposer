package incluster

import (
	"path"

	"github.com/cyverse-de/app-exposer/constants"
	"github.com/cyverse-de/model/v10"

	apiv1 "k8s.io/api/core/v1"
)

// fileTransferCommand returns a []string containing the command to fire up the vice-file-transfers service.
func fileTransferCommand(job *model.Job) []string {
	retval := []string{
		"/bin/vice-file-transfers",
		"--listen-port", "60001",
		"--user", job.Submitter,
		"--excludes-file", path.Join(constants.ExcludesMountPath, constants.ExcludesFileName),
		"--path-list-file", path.Join(constants.InputPathListMountPath, constants.InputPathListFileName),
		"--upload-destination", job.OutputDirectory(),
		"--irods-config", constants.IRODSConfigFilePath,
		"--invocation-id", job.InvocationID,
	}
	for _, fm := range job.FileMetadata {
		retval = append(retval, fm.Argument()...)
	}
	return retval
}

// fileTransferVolumeMounts returns the list of VolumeMounts needed by the fileTransfer
// container in the VICE analysis pod. Each VolumeMount should correspond to one of the
// Volumes returned by the deploymentVolumes() function. This does not call the k8s API.
func (i *Incluster) fileTransfersVolumeMounts(job *model.Job) []apiv1.VolumeMount {
	retval := []apiv1.VolumeMount{
		{
			Name:      constants.PorklockConfigVolumeName,
			MountPath: constants.PorklockConfigMountPath,
			ReadOnly:  true,
		},
		{
			Name:      persistentVolumeName(job), // Reuse the WorkingDirVolumeName even for the initContainers.
			MountPath: constants.FileTransfersInputsMountPath,
			ReadOnly:  false,
		},
		{
			Name:      constants.ExcludesVolumeName,
			MountPath: constants.ExcludesMountPath,
			ReadOnly:  true,
		},
	}

	if len(job.FilterInputsWithoutTickets()) > 0 {
		retval = append(retval, apiv1.VolumeMount{
			Name:      constants.InputPathListVolumeName,
			MountPath: constants.InputPathListMountPath,
			ReadOnly:  true,
		})
	}

	return retval
}
