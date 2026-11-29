package secret

import (
	"context"
	"testing"

	"github.com/go-test/deep"
	corev1 "k8s.io/api/core/v1"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/secret/config"
	coreIdl "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

func TestK8sSecretInjector_Inject(t *testing.T) {
	optional := true

	inputPod := corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "container1",
				},
			},
		},
	}

	successPodEnv := corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{},
			Containers: []corev1.Container{
				{
					Name: "container1",
					Env: []corev1.EnvVar{
						{
							Name:  "FLYTE_SECRETS_ENV_PREFIX",
							Value: config.DefaultSecretEnvVarPrefix,
						},
						{
							Name: config.DefaultSecretEnvVarPrefix + "GROUP_HELLO",
							ValueFrom: &corev1.EnvVarSource{
								SecretKeyRef: &corev1.SecretKeySelector{
									Key: "HELLO",
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "grOUP",
									},
									Optional: &optional,
								},
							},
						},
					},
				},
			},
		},
	}

	successPodFile := corev1.Pod{
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{
					Name: "m4ze5vkql3",
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName: "grOUP",
							Items: []corev1.KeyToPath{
								{
									Key:  "HELLO",
									Path: "hello",
								},
							},
							Optional: &optional,
						},
					},
				},
			},
			InitContainers: []corev1.Container{},
			Containers: []corev1.Container{
				{
					Name: "container1",
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "m4ze5vkql3",
							MountPath: "/etc/flyte/secrets/group",
							ReadOnly:  true,
						},
					},
					Env: []corev1.EnvVar{
						{
							Name: "FLYTE_SECRETS_FILE_PREFIX",
						},
						{
							Name:  "FLYTE_SECRETS_DEFAULT_DIR",
							Value: "/etc/flyte/secrets",
						},
					},
				},
			},
		},
	}

	successPodMultiFiles := corev1.Pod{
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{
					Name: "m4ze5vkql3",
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName: "grOUP",
							Items: []corev1.KeyToPath{
								{
									Key:  "HELLO",
									Path: "hello",
								},
								{
									Key:  "world",
									Path: "world",
								},
							},
							Optional: &optional,
						},
					},
				},
			},
			InitContainers: []corev1.Container{},
			Containers: []corev1.Container{
				{
					Name: "container1",
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "m4ze5vkql3",
							MountPath: "/etc/flyte/secrets/group",
							ReadOnly:  true,
						},
					},
					Env: []corev1.EnvVar{
						{
							Name: "FLYTE_SECRETS_FILE_PREFIX",
						},
						{
							Name:  "FLYTE_SECRETS_DEFAULT_DIR",
							Value: "/etc/flyte/secrets",
						},
					},
				},
			},
		},
	}

	// successPodEnvUserSecret: the group is used as the Secret name and the key as its data key, as-is (not encoded).
	successPodEnvUserSecret := corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{},
			Containers: []corev1.Container{
				{
					Name: "container1",
					Env: []corev1.EnvVar{
						{
							Name:  "FLYTE_SECRETS_ENV_PREFIX",
							Value: config.DefaultSecretEnvVarPrefix,
						},
						{
							Name: config.DefaultSecretEnvVarPrefix + "USERSECRET_HELLO",
							ValueFrom: &corev1.EnvVarSource{
								SecretKeyRef: &corev1.SecretKeySelector{
									Key: "hello",
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "usersecret",
									},
									Optional: &optional,
								},
							},
						},
					},
				},
			},
		},
	}

	// successPodFileAllKeys: the group is used as the Secret name and the key as its data key, as-is (not encoded).
	successPodFileAllKeys := corev1.Pod{
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{
					Name: "ovzwk3ttmvrxezlul3",
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName: "usersecret",
							Items: []corev1.KeyToPath{
								{
									Key:  "hello",
									Path: "hello",
								},
							},
							Optional: &optional,
						},
					},
				},
			},
			InitContainers: []corev1.Container{},
			Containers: []corev1.Container{
				{
					Name: "container1",
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "ovzwk3ttmvrxezlul3",
							MountPath: "/etc/flyte/secrets/usersecret",
							ReadOnly:  true,
						},
					},
					Env: []corev1.EnvVar{
						{
							Name: "FLYTE_SECRETS_FILE_PREFIX",
						},
						{
							Name:  "FLYTE_SECRETS_DEFAULT_DIR",
							Value: "/etc/flyte/secrets",
						},
					},
				},
			},
		},
	}

	// emptyPodResult: a pod without containers gets no env vars or mounts, only empty container slices.
	emptyPodResult := corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{},
			Containers:     []corev1.Container{},
		},
	}

	successPodEnvWithEnvName := corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{},
			Containers: []corev1.Container{
				{
					Name: "container1",
					Env: []corev1.EnvVar{
						{
							Name:  "FLYTE_SECRETS_ENV_PREFIX",
							Value: config.DefaultSecretEnvVarPrefix,
						},
						{
							Name: "MY_CUSTOM_ENV",
							ValueFrom: &corev1.EnvVarSource{
								SecretKeyRef: &corev1.SecretKeySelector{
									Key: "HELLO",
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "grOUP",
									},
									Optional: &optional,
								},
							},
						},
						{
							Name: config.DefaultSecretEnvVarPrefix + "GROUP_HELLO",
							ValueFrom: &corev1.EnvVarSource{
								SecretKeyRef: &corev1.SecretKeySelector{
									Key: "HELLO",
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "grOUP",
									},
									Optional: &optional,
								},
							},
						},
					},
				},
			},
		},
	}

	successPodFileWithName := corev1.Pod{
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{
					Name: "m4ze5vkql3",
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName: "grOUP",
							Items: []corev1.KeyToPath{
								{
									Key:  "HELLO",
									Path: "hello",
								},
							},
							Optional: &optional,
						},
					},
				},
			},
			InitContainers: []corev1.Container{},
			Containers: []corev1.Container{
				{
					Name: "container1",
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "m4ze5vkql3",
							MountPath: "/etc/flyte/secrets/group",
							ReadOnly:  true,
						},
					},
					Env: []corev1.EnvVar{
						{
							Name:  "MY_CUSTOM_ENV",
							Value: "/etc/flyte/secrets/group/hello",
						},
						{
							Name: "FLYTE_SECRETS_FILE_PREFIX",
						},
						{
							Name:  "FLYTE_SECRETS_DEFAULT_DIR",
							Value: "/etc/flyte/secrets",
						},
					},
				},
			},
		},
	}

	ctx := context.Background()
	type args struct {
		secret *coreIdl.Secret
		p      *corev1.Pod
	}
	tests := []struct {
		name    string
		args    args
		want    *corev1.Pod
		wantErr bool
	}{
		{name: "require group", args: args{secret: &coreIdl.Secret{Key: "HELLO", MountRequirement: coreIdl.Secret_ENV_VAR}, p: &corev1.Pod{}},
			wantErr: true},
		{name: "require key", args: args{secret: &coreIdl.Secret{Group: "grOUP", MountRequirement: coreIdl.Secret_ENV_VAR}, p: &corev1.Pod{}},
			wantErr: true},
		{name: "pod without containers", args: args{secret: &coreIdl.Secret{Group: "usersecret", Key: "hello", MountRequirement: coreIdl.Secret_ENV_VAR}, p: &corev1.Pod{}},
			want: &emptyPodResult, wantErr: false},
		{name: "env var uses the group and key as-is", args: args{secret: &coreIdl.Secret{Group: "usersecret", Key: "hello", MountRequirement: coreIdl.Secret_ENV_VAR}, p: inputPod.DeepCopy()},
			want: &successPodEnvUserSecret, wantErr: false},
		{name: "simple", args: args{secret: &coreIdl.Secret{Group: "grOUP", Key: "HELLO", MountRequirement: coreIdl.Secret_ENV_VAR}, p: inputPod.DeepCopy()},
			want: &successPodEnv, wantErr: false},
		{name: "simple with env_name", args: args{secret: &coreIdl.Secret{Group: "grOUP", Key: "HELLO", MountRequirement: coreIdl.Secret_ENV_VAR, EnvVar: "MY_CUSTOM_ENV"}, p: inputPod.DeepCopy()},
			want: &successPodEnvWithEnvName, wantErr: false},
		{name: "require file single", args: args{secret: &coreIdl.Secret{Group: "grOUP", Key: "HELLO", MountRequirement: coreIdl.Secret_FILE},
			p: inputPod.DeepCopy()},
			want: &successPodFile, wantErr: false},
		{name: "require file single with name", args: args{secret: &coreIdl.Secret{Group: "grOUP", Key: "HELLO", MountRequirement: coreIdl.Secret_FILE, EnvVar: "MY_CUSTOM_ENV"},
			p: inputPod.DeepCopy()},
			want: &successPodFileWithName, wantErr: false},
		{name: "require file multiple from same secret group", args: args{secret: &coreIdl.Secret{Group: "grOUP", Key: "world", MountRequirement: coreIdl.Secret_FILE},
			p: successPodFile.DeepCopy()},
			want: &successPodMultiFiles, wantErr: false},
		{name: "require group for file", args: args{secret: &coreIdl.Secret{Key: "hello", MountRequirement: coreIdl.Secret_FILE},
			p: inputPod.DeepCopy()},
			wantErr: true},
		{name: "require file all keys", args: args{secret: &coreIdl.Secret{Group: "usersecret", Key: "hello", MountRequirement: coreIdl.Secret_FILE},
			p: inputPod.DeepCopy()},
			want: &successPodFileAllKeys, wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i := K8sSecretInjector{cfg: &config.Config{SecretEnvVarPrefix: config.DefaultSecretEnvVarPrefix}}
			got, _, err := i.Inject(ctx, tt.args.secret, tt.args.p)
			if (err != nil) != tt.wantErr {
				t.Errorf("Inject() error = %v, wantErr %v", err, tt.wantErr)
				return
			} else if err != nil {
				return
			}

			if diff := deep.Equal(got, tt.want); diff != nil {
				t.Errorf("Inject() Diff = %v\r\n got = %v\r\n want = %v", diff, got, tt.want)
			}
		})
	}
}
