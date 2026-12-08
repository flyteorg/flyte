from buf.validate import validate_pb2 as _validate_pb2
from flyteidl2.artifact import artifact_pb2 as _artifact_pb2
from flyteidl2.common import identifier_pb2 as _identifier_pb2
from flyteidl2.common import list_pb2 as _list_pb2
from flyteidl2.core import artifact_id_pb2 as _artifact_id_pb2
from google.protobuf import timestamp_pb2 as _timestamp_pb2
from google.protobuf.internal import containers as _containers
from google.protobuf import descriptor as _descriptor
from google.protobuf import message as _message
from typing import ClassVar as _ClassVar, Iterable as _Iterable, Mapping as _Mapping, Optional as _Optional, Union as _Union

DESCRIPTOR: _descriptor.FileDescriptor

class CreateArtifactRequest(_message.Message):
    __slots__ = ["artifact_id", "spec"]
    ARTIFACT_ID_FIELD_NUMBER: _ClassVar[int]
    SPEC_FIELD_NUMBER: _ClassVar[int]
    artifact_id: _artifact_pb2.ArtifactIdentifier
    spec: _artifact_pb2.ArtifactSpec
    def __init__(self, artifact_id: _Optional[_Union[_artifact_pb2.ArtifactIdentifier, _Mapping]] = ..., spec: _Optional[_Union[_artifact_pb2.ArtifactSpec, _Mapping]] = ...) -> None: ...

class CreateArtifactResponse(_message.Message):
    __slots__ = ["artifact"]
    ARTIFACT_FIELD_NUMBER: _ClassVar[int]
    artifact: _artifact_pb2.Artifact
    def __init__(self, artifact: _Optional[_Union[_artifact_pb2.Artifact, _Mapping]] = ...) -> None: ...

class GetArtifactRequest(_message.Message):
    __slots__ = ["name", "version"]
    NAME_FIELD_NUMBER: _ClassVar[int]
    VERSION_FIELD_NUMBER: _ClassVar[int]
    name: _artifact_pb2.ArtifactName
    version: str
    def __init__(self, name: _Optional[_Union[_artifact_pb2.ArtifactName, _Mapping]] = ..., version: _Optional[str] = ...) -> None: ...

class GetArtifactResponse(_message.Message):
    __slots__ = ["artifact"]
    ARTIFACT_FIELD_NUMBER: _ClassVar[int]
    artifact: _artifact_pb2.Artifact
    def __init__(self, artifact: _Optional[_Union[_artifact_pb2.Artifact, _Mapping]] = ...) -> None: ...

class ListArtifactsRequest(_message.Message):
    __slots__ = ["request", "project_id", "name", "latest_per_partition"]
    REQUEST_FIELD_NUMBER: _ClassVar[int]
    PROJECT_ID_FIELD_NUMBER: _ClassVar[int]
    NAME_FIELD_NUMBER: _ClassVar[int]
    LATEST_PER_PARTITION_FIELD_NUMBER: _ClassVar[int]
    request: _list_pb2.ListRequest
    project_id: _identifier_pb2.ProjectIdentifier
    name: str
    latest_per_partition: bool
    def __init__(self, request: _Optional[_Union[_list_pb2.ListRequest, _Mapping]] = ..., project_id: _Optional[_Union[_identifier_pb2.ProjectIdentifier, _Mapping]] = ..., name: _Optional[str] = ..., latest_per_partition: bool = ...) -> None: ...

class ListArtifactsResponse(_message.Message):
    __slots__ = ["artifacts", "token"]
    ARTIFACTS_FIELD_NUMBER: _ClassVar[int]
    TOKEN_FIELD_NUMBER: _ClassVar[int]
    artifacts: _containers.RepeatedCompositeFieldContainer[_artifact_pb2.Artifact]
    token: str
    def __init__(self, artifacts: _Optional[_Iterable[_Union[_artifact_pb2.Artifact, _Mapping]]] = ..., token: _Optional[str] = ...) -> None: ...

class ListArtifactNamesRequest(_message.Message):
    __slots__ = ["request", "project_id", "org"]
    REQUEST_FIELD_NUMBER: _ClassVar[int]
    PROJECT_ID_FIELD_NUMBER: _ClassVar[int]
    ORG_FIELD_NUMBER: _ClassVar[int]
    request: _list_pb2.ListRequest
    project_id: _identifier_pb2.ProjectIdentifier
    org: str
    def __init__(self, request: _Optional[_Union[_list_pb2.ListRequest, _Mapping]] = ..., project_id: _Optional[_Union[_identifier_pb2.ProjectIdentifier, _Mapping]] = ..., org: _Optional[str] = ...) -> None: ...

class ArtifactGroup(_message.Message):
    __slots__ = ["latest", "versions", "partition_schema", "latest_time_partition", "latest_partitions"]
    LATEST_FIELD_NUMBER: _ClassVar[int]
    VERSIONS_FIELD_NUMBER: _ClassVar[int]
    PARTITION_SCHEMA_FIELD_NUMBER: _ClassVar[int]
    LATEST_TIME_PARTITION_FIELD_NUMBER: _ClassVar[int]
    LATEST_PARTITIONS_FIELD_NUMBER: _ClassVar[int]
    latest: _artifact_pb2.Artifact
    versions: int
    partition_schema: _artifact_pb2.ArtifactPartitionSchema
    latest_time_partition: _timestamp_pb2.Timestamp
    latest_partitions: _containers.RepeatedCompositeFieldContainer[_artifact_id_pb2.Partitions]
    def __init__(self, latest: _Optional[_Union[_artifact_pb2.Artifact, _Mapping]] = ..., versions: _Optional[int] = ..., partition_schema: _Optional[_Union[_artifact_pb2.ArtifactPartitionSchema, _Mapping]] = ..., latest_time_partition: _Optional[_Union[_timestamp_pb2.Timestamp, _Mapping]] = ..., latest_partitions: _Optional[_Iterable[_Union[_artifact_id_pb2.Partitions, _Mapping]]] = ...) -> None: ...

class ListArtifactNamesResponse(_message.Message):
    __slots__ = ["groups", "token"]
    GROUPS_FIELD_NUMBER: _ClassVar[int]
    TOKEN_FIELD_NUMBER: _ClassVar[int]
    groups: _containers.RepeatedCompositeFieldContainer[ArtifactGroup]
    token: str
    def __init__(self, groups: _Optional[_Iterable[_Union[ArtifactGroup, _Mapping]]] = ..., token: _Optional[str] = ...) -> None: ...

class ListArtifactMetadataKeysRequest(_message.Message):
    __slots__ = ["project_id", "name", "org"]
    PROJECT_ID_FIELD_NUMBER: _ClassVar[int]
    NAME_FIELD_NUMBER: _ClassVar[int]
    ORG_FIELD_NUMBER: _ClassVar[int]
    project_id: _identifier_pb2.ProjectIdentifier
    name: str
    org: str
    def __init__(self, project_id: _Optional[_Union[_identifier_pb2.ProjectIdentifier, _Mapping]] = ..., name: _Optional[str] = ..., org: _Optional[str] = ...) -> None: ...

class ListArtifactMetadataKeysResponse(_message.Message):
    __slots__ = ["keys"]
    KEYS_FIELD_NUMBER: _ClassVar[int]
    keys: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, keys: _Optional[_Iterable[str]] = ...) -> None: ...

class DeclareArtifactRequest(_message.Message):
    __slots__ = ["name", "partition_schema"]
    NAME_FIELD_NUMBER: _ClassVar[int]
    PARTITION_SCHEMA_FIELD_NUMBER: _ClassVar[int]
    name: _artifact_pb2.ArtifactName
    partition_schema: _artifact_pb2.ArtifactPartitionSchema
    def __init__(self, name: _Optional[_Union[_artifact_pb2.ArtifactName, _Mapping]] = ..., partition_schema: _Optional[_Union[_artifact_pb2.ArtifactPartitionSchema, _Mapping]] = ...) -> None: ...

class DeclareArtifactResponse(_message.Message):
    __slots__ = ["partition_schema"]
    PARTITION_SCHEMA_FIELD_NUMBER: _ClassVar[int]
    partition_schema: _artifact_pb2.ArtifactPartitionSchema
    def __init__(self, partition_schema: _Optional[_Union[_artifact_pb2.ArtifactPartitionSchema, _Mapping]] = ...) -> None: ...

class GetArtifactSchemaRequest(_message.Message):
    __slots__ = ["name"]
    NAME_FIELD_NUMBER: _ClassVar[int]
    name: _artifact_pb2.ArtifactName
    def __init__(self, name: _Optional[_Union[_artifact_pb2.ArtifactName, _Mapping]] = ...) -> None: ...

class GetArtifactSchemaResponse(_message.Message):
    __slots__ = ["partition_schema", "declared"]
    PARTITION_SCHEMA_FIELD_NUMBER: _ClassVar[int]
    DECLARED_FIELD_NUMBER: _ClassVar[int]
    partition_schema: _artifact_pb2.ArtifactPartitionSchema
    declared: bool
    def __init__(self, partition_schema: _Optional[_Union[_artifact_pb2.ArtifactPartitionSchema, _Mapping]] = ..., declared: bool = ...) -> None: ...

class ListPartitionValuesRequest(_message.Message):
    __slots__ = ["request", "project_id", "name", "key"]
    REQUEST_FIELD_NUMBER: _ClassVar[int]
    PROJECT_ID_FIELD_NUMBER: _ClassVar[int]
    NAME_FIELD_NUMBER: _ClassVar[int]
    KEY_FIELD_NUMBER: _ClassVar[int]
    request: _list_pb2.ListRequest
    project_id: _identifier_pb2.ProjectIdentifier
    name: str
    key: str
    def __init__(self, request: _Optional[_Union[_list_pb2.ListRequest, _Mapping]] = ..., project_id: _Optional[_Union[_identifier_pb2.ProjectIdentifier, _Mapping]] = ..., name: _Optional[str] = ..., key: _Optional[str] = ...) -> None: ...

class ListPartitionValuesResponse(_message.Message):
    __slots__ = ["values"]
    VALUES_FIELD_NUMBER: _ClassVar[int]
    values: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, values: _Optional[_Iterable[str]] = ...) -> None: ...

class DeleteArtifactRequest(_message.Message):
    __slots__ = ["artifact_id"]
    ARTIFACT_ID_FIELD_NUMBER: _ClassVar[int]
    artifact_id: _artifact_pb2.ArtifactIdentifier
    def __init__(self, artifact_id: _Optional[_Union[_artifact_pb2.ArtifactIdentifier, _Mapping]] = ...) -> None: ...

class DeleteArtifactResponse(_message.Message):
    __slots__ = []
    def __init__(self) -> None: ...
