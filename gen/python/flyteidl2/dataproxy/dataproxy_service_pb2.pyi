from buf.validate import validate_pb2 as _validate_pb2
from flyteidl2.app import app_definition_pb2 as _app_definition_pb2
from flyteidl2.common import identifier_pb2 as _identifier_pb2
from flyteidl2.common import run_pb2 as _run_pb2
from flyteidl2.logs.dataplane import payload_pb2 as _payload_pb2
from flyteidl2.task import common_pb2 as _common_pb2
from flyteidl2.task import task_definition_pb2 as _task_definition_pb2
from flyteidl2.workflow import run_definition_pb2 as _run_definition_pb2
from google.protobuf import duration_pb2 as _duration_pb2
from google.protobuf import timestamp_pb2 as _timestamp_pb2
from google.protobuf.internal import containers as _containers
from google.protobuf.internal import enum_type_wrapper as _enum_type_wrapper
from google.protobuf import descriptor as _descriptor
from google.protobuf import message as _message
from typing import ClassVar as _ClassVar, Iterable as _Iterable, Mapping as _Mapping, Optional as _Optional, Union as _Union

DESCRIPTOR: _descriptor.FileDescriptor

class ArtifactType(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = []
    ARTIFACT_TYPE_UNSPECIFIED: _ClassVar[ArtifactType]
    ARTIFACT_TYPE_REPORT: _ClassVar[ArtifactType]
    ARTIFACT_TYPE_CODE_BUNDLE: _ClassVar[ArtifactType]

class CredentialAccess(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = []
    CREDENTIAL_ACCESS_UNSPECIFIED: _ClassVar[CredentialAccess]
    CREDENTIAL_ACCESS_READ: _ClassVar[CredentialAccess]
    CREDENTIAL_ACCESS_READ_WRITE: _ClassVar[CredentialAccess]
ARTIFACT_TYPE_UNSPECIFIED: ArtifactType
ARTIFACT_TYPE_REPORT: ArtifactType
ARTIFACT_TYPE_CODE_BUNDLE: ArtifactType
CREDENTIAL_ACCESS_UNSPECIFIED: CredentialAccess
CREDENTIAL_ACCESS_READ: CredentialAccess
CREDENTIAL_ACCESS_READ_WRITE: CredentialAccess

class ProjectDataArea(_message.Message):
    __slots__ = []
    def __init__(self) -> None: ...

class MetadataStore(_message.Message):
    __slots__ = ["run_name", "action_name"]
    RUN_NAME_FIELD_NUMBER: _ClassVar[int]
    ACTION_NAME_FIELD_NUMBER: _ClassVar[int]
    run_name: str
    action_name: str
    def __init__(self, run_name: _Optional[str] = ..., action_name: _Optional[str] = ...) -> None: ...

class VolumeData(_message.Message):
    __slots__ = ["action_output", "artifact_version"]
    ACTION_OUTPUT_FIELD_NUMBER: _ClassVar[int]
    ARTIFACT_VERSION_FIELD_NUMBER: _ClassVar[int]
    action_output: ActionOutput
    artifact_version: ArtifactVersion
    def __init__(self, action_output: _Optional[_Union[ActionOutput, _Mapping]] = ..., artifact_version: _Optional[_Union[ArtifactVersion, _Mapping]] = ...) -> None: ...

class ActionOutput(_message.Message):
    __slots__ = ["run_name", "action_name", "output_name"]
    RUN_NAME_FIELD_NUMBER: _ClassVar[int]
    ACTION_NAME_FIELD_NUMBER: _ClassVar[int]
    OUTPUT_NAME_FIELD_NUMBER: _ClassVar[int]
    run_name: str
    action_name: str
    output_name: str
    def __init__(self, run_name: _Optional[str] = ..., action_name: _Optional[str] = ..., output_name: _Optional[str] = ...) -> None: ...

class ArtifactVersion(_message.Message):
    __slots__ = ["name", "version"]
    NAME_FIELD_NUMBER: _ClassVar[int]
    VERSION_FIELD_NUMBER: _ClassVar[int]
    name: str
    version: str
    def __init__(self, name: _Optional[str] = ..., version: _Optional[str] = ...) -> None: ...

class GetStorageCredentialsRequest(_message.Message):
    __slots__ = ["scope", "organization", "project_data", "volume", "metadata_store", "access", "subpaths", "duration"]
    SCOPE_FIELD_NUMBER: _ClassVar[int]
    ORGANIZATION_FIELD_NUMBER: _ClassVar[int]
    PROJECT_DATA_FIELD_NUMBER: _ClassVar[int]
    VOLUME_FIELD_NUMBER: _ClassVar[int]
    METADATA_STORE_FIELD_NUMBER: _ClassVar[int]
    ACCESS_FIELD_NUMBER: _ClassVar[int]
    SUBPATHS_FIELD_NUMBER: _ClassVar[int]
    DURATION_FIELD_NUMBER: _ClassVar[int]
    scope: _identifier_pb2.ProjectIdentifier
    organization: _identifier_pb2.OrgIdentifier
    project_data: ProjectDataArea
    volume: VolumeData
    metadata_store: MetadataStore
    access: CredentialAccess
    subpaths: _containers.RepeatedScalarFieldContainer[str]
    duration: _duration_pb2.Duration
    def __init__(self, scope: _Optional[_Union[_identifier_pb2.ProjectIdentifier, _Mapping]] = ..., organization: _Optional[_Union[_identifier_pb2.OrgIdentifier, _Mapping]] = ..., project_data: _Optional[_Union[ProjectDataArea, _Mapping]] = ..., volume: _Optional[_Union[VolumeData, _Mapping]] = ..., metadata_store: _Optional[_Union[MetadataStore, _Mapping]] = ..., access: _Optional[_Union[CredentialAccess, str]] = ..., subpaths: _Optional[_Iterable[str]] = ..., duration: _Optional[_Union[_duration_pb2.Duration, _Mapping]] = ...) -> None: ...

class GetStorageCredentialsResponse(_message.Message):
    __slots__ = ["grants"]
    GRANTS_FIELD_NUMBER: _ClassVar[int]
    grants: _containers.RepeatedCompositeFieldContainer[StorageGrant]
    def __init__(self, grants: _Optional[_Iterable[_Union[StorageGrant, _Mapping]]] = ...) -> None: ...

class StorageGrant(_message.Message):
    __slots__ = ["bucket_uri", "prefixes", "access", "expiration", "store_enforced", "aws", "gcp", "azure_sas", "azure_token"]
    BUCKET_URI_FIELD_NUMBER: _ClassVar[int]
    PREFIXES_FIELD_NUMBER: _ClassVar[int]
    ACCESS_FIELD_NUMBER: _ClassVar[int]
    EXPIRATION_FIELD_NUMBER: _ClassVar[int]
    STORE_ENFORCED_FIELD_NUMBER: _ClassVar[int]
    AWS_FIELD_NUMBER: _ClassVar[int]
    GCP_FIELD_NUMBER: _ClassVar[int]
    AZURE_SAS_FIELD_NUMBER: _ClassVar[int]
    AZURE_TOKEN_FIELD_NUMBER: _ClassVar[int]
    bucket_uri: str
    prefixes: _containers.RepeatedScalarFieldContainer[str]
    access: CredentialAccess
    expiration: _timestamp_pb2.Timestamp
    store_enforced: bool
    aws: AwsCredentials
    gcp: GcpAccessToken
    azure_sas: AzureSas
    azure_token: AzureAccessToken
    def __init__(self, bucket_uri: _Optional[str] = ..., prefixes: _Optional[_Iterable[str]] = ..., access: _Optional[_Union[CredentialAccess, str]] = ..., expiration: _Optional[_Union[_timestamp_pb2.Timestamp, _Mapping]] = ..., store_enforced: bool = ..., aws: _Optional[_Union[AwsCredentials, _Mapping]] = ..., gcp: _Optional[_Union[GcpAccessToken, _Mapping]] = ..., azure_sas: _Optional[_Union[AzureSas, _Mapping]] = ..., azure_token: _Optional[_Union[AzureAccessToken, _Mapping]] = ...) -> None: ...

class AwsCredentials(_message.Message):
    __slots__ = ["access_key_id", "secret_access_key", "session_token"]
    ACCESS_KEY_ID_FIELD_NUMBER: _ClassVar[int]
    SECRET_ACCESS_KEY_FIELD_NUMBER: _ClassVar[int]
    SESSION_TOKEN_FIELD_NUMBER: _ClassVar[int]
    access_key_id: str
    secret_access_key: str
    session_token: str
    def __init__(self, access_key_id: _Optional[str] = ..., secret_access_key: _Optional[str] = ..., session_token: _Optional[str] = ...) -> None: ...

class GcpAccessToken(_message.Message):
    __slots__ = ["token"]
    TOKEN_FIELD_NUMBER: _ClassVar[int]
    token: str
    def __init__(self, token: _Optional[str] = ...) -> None: ...

class AzureSas(_message.Message):
    __slots__ = ["query"]
    QUERY_FIELD_NUMBER: _ClassVar[int]
    query: str
    def __init__(self, query: _Optional[str] = ...) -> None: ...

class AzureAccessToken(_message.Message):
    __slots__ = ["token"]
    TOKEN_FIELD_NUMBER: _ClassVar[int]
    token: str
    def __init__(self, token: _Optional[str] = ...) -> None: ...

class GetRegistryCredentialsRequest(_message.Message):
    __slots__ = ["scope", "registry", "access", "duration"]
    SCOPE_FIELD_NUMBER: _ClassVar[int]
    REGISTRY_FIELD_NUMBER: _ClassVar[int]
    ACCESS_FIELD_NUMBER: _ClassVar[int]
    DURATION_FIELD_NUMBER: _ClassVar[int]
    scope: _identifier_pb2.ProjectIdentifier
    registry: ImageRegistry
    access: CredentialAccess
    duration: _duration_pb2.Duration
    def __init__(self, scope: _Optional[_Union[_identifier_pb2.ProjectIdentifier, _Mapping]] = ..., registry: _Optional[_Union[ImageRegistry, _Mapping]] = ..., access: _Optional[_Union[CredentialAccess, str]] = ..., duration: _Optional[_Union[_duration_pb2.Duration, _Mapping]] = ...) -> None: ...

class ImageRegistry(_message.Message):
    __slots__ = ["host", "repository"]
    HOST_FIELD_NUMBER: _ClassVar[int]
    REPOSITORY_FIELD_NUMBER: _ClassVar[int]
    host: str
    repository: str
    def __init__(self, host: _Optional[str] = ..., repository: _Optional[str] = ...) -> None: ...

class GetRegistryCredentialsResponse(_message.Message):
    __slots__ = ["login", "expiration"]
    LOGIN_FIELD_NUMBER: _ClassVar[int]
    EXPIRATION_FIELD_NUMBER: _ClassVar[int]
    login: RegistryLogin
    expiration: _timestamp_pb2.Timestamp
    def __init__(self, login: _Optional[_Union[RegistryLogin, _Mapping]] = ..., expiration: _Optional[_Union[_timestamp_pb2.Timestamp, _Mapping]] = ...) -> None: ...

class RegistryLogin(_message.Message):
    __slots__ = ["host", "username", "password"]
    HOST_FIELD_NUMBER: _ClassVar[int]
    USERNAME_FIELD_NUMBER: _ClassVar[int]
    PASSWORD_FIELD_NUMBER: _ClassVar[int]
    host: str
    username: str
    password: str
    def __init__(self, host: _Optional[str] = ..., username: _Optional[str] = ..., password: _Optional[str] = ...) -> None: ...

class CreateUploadLocationRequest(_message.Message):
    __slots__ = ["project", "domain", "filename", "expires_in", "content_md5", "filename_root", "add_content_md5_metadata", "org", "content_length", "queue"]
    PROJECT_FIELD_NUMBER: _ClassVar[int]
    DOMAIN_FIELD_NUMBER: _ClassVar[int]
    FILENAME_FIELD_NUMBER: _ClassVar[int]
    EXPIRES_IN_FIELD_NUMBER: _ClassVar[int]
    CONTENT_MD5_FIELD_NUMBER: _ClassVar[int]
    FILENAME_ROOT_FIELD_NUMBER: _ClassVar[int]
    ADD_CONTENT_MD5_METADATA_FIELD_NUMBER: _ClassVar[int]
    ORG_FIELD_NUMBER: _ClassVar[int]
    CONTENT_LENGTH_FIELD_NUMBER: _ClassVar[int]
    QUEUE_FIELD_NUMBER: _ClassVar[int]
    project: str
    domain: str
    filename: str
    expires_in: _duration_pb2.Duration
    content_md5: bytes
    filename_root: str
    add_content_md5_metadata: bool
    org: str
    content_length: int
    queue: str
    def __init__(self, project: _Optional[str] = ..., domain: _Optional[str] = ..., filename: _Optional[str] = ..., expires_in: _Optional[_Union[_duration_pb2.Duration, _Mapping]] = ..., content_md5: _Optional[bytes] = ..., filename_root: _Optional[str] = ..., add_content_md5_metadata: bool = ..., org: _Optional[str] = ..., content_length: _Optional[int] = ..., queue: _Optional[str] = ...) -> None: ...

class CreateUploadLocationResponse(_message.Message):
    __slots__ = ["signed_url", "native_url", "expires_at", "headers"]
    class HeadersEntry(_message.Message):
        __slots__ = ["key", "value"]
        KEY_FIELD_NUMBER: _ClassVar[int]
        VALUE_FIELD_NUMBER: _ClassVar[int]
        key: str
        value: str
        def __init__(self, key: _Optional[str] = ..., value: _Optional[str] = ...) -> None: ...
    SIGNED_URL_FIELD_NUMBER: _ClassVar[int]
    NATIVE_URL_FIELD_NUMBER: _ClassVar[int]
    EXPIRES_AT_FIELD_NUMBER: _ClassVar[int]
    HEADERS_FIELD_NUMBER: _ClassVar[int]
    signed_url: str
    native_url: str
    expires_at: _timestamp_pb2.Timestamp
    headers: _containers.ScalarMap[str, str]
    def __init__(self, signed_url: _Optional[str] = ..., native_url: _Optional[str] = ..., expires_at: _Optional[_Union[_timestamp_pb2.Timestamp, _Mapping]] = ..., headers: _Optional[_Mapping[str, str]] = ...) -> None: ...

class UploadInputsRequest(_message.Message):
    __slots__ = ["run_id", "project_id", "task_id", "task_spec", "trigger_name", "inputs", "base_dir", "queue", "for_trigger"]
    RUN_ID_FIELD_NUMBER: _ClassVar[int]
    PROJECT_ID_FIELD_NUMBER: _ClassVar[int]
    TASK_ID_FIELD_NUMBER: _ClassVar[int]
    TASK_SPEC_FIELD_NUMBER: _ClassVar[int]
    TRIGGER_NAME_FIELD_NUMBER: _ClassVar[int]
    INPUTS_FIELD_NUMBER: _ClassVar[int]
    BASE_DIR_FIELD_NUMBER: _ClassVar[int]
    QUEUE_FIELD_NUMBER: _ClassVar[int]
    FOR_TRIGGER_FIELD_NUMBER: _ClassVar[int]
    run_id: _identifier_pb2.RunIdentifier
    project_id: _identifier_pb2.ProjectIdentifier
    task_id: _task_definition_pb2.TaskIdentifier
    task_spec: _task_definition_pb2.TaskSpec
    trigger_name: _identifier_pb2.TriggerName
    inputs: _common_pb2.Inputs
    base_dir: str
    queue: str
    for_trigger: bool
    def __init__(self, run_id: _Optional[_Union[_identifier_pb2.RunIdentifier, _Mapping]] = ..., project_id: _Optional[_Union[_identifier_pb2.ProjectIdentifier, _Mapping]] = ..., task_id: _Optional[_Union[_task_definition_pb2.TaskIdentifier, _Mapping]] = ..., task_spec: _Optional[_Union[_task_definition_pb2.TaskSpec, _Mapping]] = ..., trigger_name: _Optional[_Union[_identifier_pb2.TriggerName, _Mapping]] = ..., inputs: _Optional[_Union[_common_pb2.Inputs, _Mapping]] = ..., base_dir: _Optional[str] = ..., queue: _Optional[str] = ..., for_trigger: bool = ...) -> None: ...

class UploadInputsResponse(_message.Message):
    __slots__ = ["offloaded_input_data"]
    OFFLOADED_INPUT_DATA_FIELD_NUMBER: _ClassVar[int]
    offloaded_input_data: _run_pb2.OffloadedInputData
    def __init__(self, offloaded_input_data: _Optional[_Union[_run_pb2.OffloadedInputData, _Mapping]] = ...) -> None: ...

class PreSignedURLs(_message.Message):
    __slots__ = ["signed_url", "expires_at"]
    SIGNED_URL_FIELD_NUMBER: _ClassVar[int]
    EXPIRES_AT_FIELD_NUMBER: _ClassVar[int]
    signed_url: _containers.RepeatedScalarFieldContainer[str]
    expires_at: _timestamp_pb2.Timestamp
    def __init__(self, signed_url: _Optional[_Iterable[str]] = ..., expires_at: _Optional[_Union[_timestamp_pb2.Timestamp, _Mapping]] = ...) -> None: ...

class CreateDownloadLinkRequest(_message.Message):
    __slots__ = ["artifact_type", "expires_in", "action_attempt_id", "app_id", "task_id"]
    ARTIFACT_TYPE_FIELD_NUMBER: _ClassVar[int]
    EXPIRES_IN_FIELD_NUMBER: _ClassVar[int]
    ACTION_ATTEMPT_ID_FIELD_NUMBER: _ClassVar[int]
    APP_ID_FIELD_NUMBER: _ClassVar[int]
    TASK_ID_FIELD_NUMBER: _ClassVar[int]
    artifact_type: ArtifactType
    expires_in: _duration_pb2.Duration
    action_attempt_id: _identifier_pb2.ActionAttemptIdentifier
    app_id: _app_definition_pb2.Identifier
    task_id: _task_definition_pb2.TaskIdentifier
    def __init__(self, artifact_type: _Optional[_Union[ArtifactType, str]] = ..., expires_in: _Optional[_Union[_duration_pb2.Duration, _Mapping]] = ..., action_attempt_id: _Optional[_Union[_identifier_pb2.ActionAttemptIdentifier, _Mapping]] = ..., app_id: _Optional[_Union[_app_definition_pb2.Identifier, _Mapping]] = ..., task_id: _Optional[_Union[_task_definition_pb2.TaskIdentifier, _Mapping]] = ...) -> None: ...

class CreateDownloadLinkResponse(_message.Message):
    __slots__ = ["pre_signed_urls"]
    PRE_SIGNED_URLS_FIELD_NUMBER: _ClassVar[int]
    pre_signed_urls: PreSignedURLs
    def __init__(self, pre_signed_urls: _Optional[_Union[PreSignedURLs, _Mapping]] = ...) -> None: ...

class GetActionDataRequest(_message.Message):
    __slots__ = ["action_id", "run_source"]
    ACTION_ID_FIELD_NUMBER: _ClassVar[int]
    RUN_SOURCE_FIELD_NUMBER: _ClassVar[int]
    action_id: _identifier_pb2.ActionIdentifier
    run_source: _run_definition_pb2.RunSource
    def __init__(self, action_id: _Optional[_Union[_identifier_pb2.ActionIdentifier, _Mapping]] = ..., run_source: _Optional[_Union[_run_definition_pb2.RunSource, str]] = ...) -> None: ...

class GetActionDataResponse(_message.Message):
    __slots__ = ["inputs", "outputs", "inputs_uri", "outputs_uri"]
    INPUTS_FIELD_NUMBER: _ClassVar[int]
    OUTPUTS_FIELD_NUMBER: _ClassVar[int]
    INPUTS_URI_FIELD_NUMBER: _ClassVar[int]
    OUTPUTS_URI_FIELD_NUMBER: _ClassVar[int]
    inputs: _common_pb2.Inputs
    outputs: _common_pb2.Outputs
    inputs_uri: str
    outputs_uri: str
    def __init__(self, inputs: _Optional[_Union[_common_pb2.Inputs, _Mapping]] = ..., outputs: _Optional[_Union[_common_pb2.Outputs, _Mapping]] = ..., inputs_uri: _Optional[str] = ..., outputs_uri: _Optional[str] = ...) -> None: ...

class TailLogsRequest(_message.Message):
    __slots__ = ["action_id", "attempt", "primary_pod", "all_pods", "pod_name", "connector_endpoint"]
    ACTION_ID_FIELD_NUMBER: _ClassVar[int]
    ATTEMPT_FIELD_NUMBER: _ClassVar[int]
    PRIMARY_POD_FIELD_NUMBER: _ClassVar[int]
    ALL_PODS_FIELD_NUMBER: _ClassVar[int]
    POD_NAME_FIELD_NUMBER: _ClassVar[int]
    CONNECTOR_ENDPOINT_FIELD_NUMBER: _ClassVar[int]
    action_id: _identifier_pb2.ActionIdentifier
    attempt: int
    primary_pod: bool
    all_pods: bool
    pod_name: str
    connector_endpoint: str
    def __init__(self, action_id: _Optional[_Union[_identifier_pb2.ActionIdentifier, _Mapping]] = ..., attempt: _Optional[int] = ..., primary_pod: bool = ..., all_pods: bool = ..., pod_name: _Optional[str] = ..., connector_endpoint: _Optional[str] = ...) -> None: ...

class TailLogsResponse(_message.Message):
    __slots__ = ["logs"]
    class Logs(_message.Message):
        __slots__ = ["lines", "container"]
        LINES_FIELD_NUMBER: _ClassVar[int]
        CONTAINER_FIELD_NUMBER: _ClassVar[int]
        lines: _containers.RepeatedCompositeFieldContainer[_payload_pb2.LogLine]
        container: _payload_pb2.ContainerIdentifier
        def __init__(self, lines: _Optional[_Iterable[_Union[_payload_pb2.LogLine, _Mapping]]] = ..., container: _Optional[_Union[_payload_pb2.ContainerIdentifier, _Mapping]] = ...) -> None: ...
    LOGS_FIELD_NUMBER: _ClassVar[int]
    logs: _containers.RepeatedCompositeFieldContainer[TailLogsResponse.Logs]
    def __init__(self, logs: _Optional[_Iterable[_Union[TailLogsResponse.Logs, _Mapping]]] = ...) -> None: ...
