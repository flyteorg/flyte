from buf.validate import validate_pb2 as _validate_pb2
from flyteidl2.core import artifact_id_pb2 as _artifact_id_pb2
from flyteidl2.core import interface_pb2 as _interface_pb2
from flyteidl2.core import literals_pb2 as _literals_pb2
from flyteidl2.core import types_pb2 as _types_pb2
from google.protobuf import timestamp_pb2 as _timestamp_pb2
from google.protobuf.internal import containers as _containers
from google.protobuf.internal import enum_type_wrapper as _enum_type_wrapper
from google.protobuf import descriptor as _descriptor
from google.protobuf import message as _message
from typing import ClassVar as _ClassVar, Iterable as _Iterable, Mapping as _Mapping, Optional as _Optional, Union as _Union

DESCRIPTOR: _descriptor.FileDescriptor

class FixedRateUnit(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = []
    FIXED_RATE_UNIT_UNSPECIFIED: _ClassVar[FixedRateUnit]
    FIXED_RATE_UNIT_MINUTE: _ClassVar[FixedRateUnit]
    FIXED_RATE_UNIT_HOUR: _ClassVar[FixedRateUnit]
    FIXED_RATE_UNIT_DAY: _ClassVar[FixedRateUnit]

class TriggerAutomationSpecType(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = []
    TYPE_UNSPECIFIED: _ClassVar[TriggerAutomationSpecType]
    TYPE_NONE: _ClassVar[TriggerAutomationSpecType]
    TYPE_SCHEDULE: _ClassVar[TriggerAutomationSpecType]
    TYPE_ARTIFACT: _ClassVar[TriggerAutomationSpecType]

class ConcurrencyLimitBehavior(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = []
    CONCURRENCY_LIMIT_BEHAVIOR_UNSPECIFIED: _ClassVar[ConcurrencyLimitBehavior]
    CONCURRENCY_LIMIT_BEHAVIOR_SKIP: _ClassVar[ConcurrencyLimitBehavior]
FIXED_RATE_UNIT_UNSPECIFIED: FixedRateUnit
FIXED_RATE_UNIT_MINUTE: FixedRateUnit
FIXED_RATE_UNIT_HOUR: FixedRateUnit
FIXED_RATE_UNIT_DAY: FixedRateUnit
TYPE_UNSPECIFIED: TriggerAutomationSpecType
TYPE_NONE: TriggerAutomationSpecType
TYPE_SCHEDULE: TriggerAutomationSpecType
TYPE_ARTIFACT: TriggerAutomationSpecType
CONCURRENCY_LIMIT_BEHAVIOR_UNSPECIFIED: ConcurrencyLimitBehavior
CONCURRENCY_LIMIT_BEHAVIOR_SKIP: ConcurrencyLimitBehavior

class NamedParameter(_message.Message):
    __slots__ = ["name", "parameter"]
    NAME_FIELD_NUMBER: _ClassVar[int]
    PARAMETER_FIELD_NUMBER: _ClassVar[int]
    name: str
    parameter: _interface_pb2.Parameter
    def __init__(self, name: _Optional[str] = ..., parameter: _Optional[_Union[_interface_pb2.Parameter, _Mapping]] = ...) -> None: ...

class FixedRate(_message.Message):
    __slots__ = ["value", "unit", "start_time"]
    VALUE_FIELD_NUMBER: _ClassVar[int]
    UNIT_FIELD_NUMBER: _ClassVar[int]
    START_TIME_FIELD_NUMBER: _ClassVar[int]
    value: int
    unit: FixedRateUnit
    start_time: _timestamp_pb2.Timestamp
    def __init__(self, value: _Optional[int] = ..., unit: _Optional[_Union[FixedRateUnit, str]] = ..., start_time: _Optional[_Union[_timestamp_pb2.Timestamp, _Mapping]] = ...) -> None: ...

class Cron(_message.Message):
    __slots__ = ["expression", "timezone"]
    EXPRESSION_FIELD_NUMBER: _ClassVar[int]
    TIMEZONE_FIELD_NUMBER: _ClassVar[int]
    expression: str
    timezone: str
    def __init__(self, expression: _Optional[str] = ..., timezone: _Optional[str] = ...) -> None: ...

class Schedule(_message.Message):
    __slots__ = ["rate", "cron_expression", "cron", "kickoff_time_input_arg"]
    RATE_FIELD_NUMBER: _ClassVar[int]
    CRON_EXPRESSION_FIELD_NUMBER: _ClassVar[int]
    CRON_FIELD_NUMBER: _ClassVar[int]
    KICKOFF_TIME_INPUT_ARG_FIELD_NUMBER: _ClassVar[int]
    rate: FixedRate
    cron_expression: str
    cron: Cron
    kickoff_time_input_arg: str
    def __init__(self, rate: _Optional[_Union[FixedRate, _Mapping]] = ..., cron_expression: _Optional[str] = ..., cron: _Optional[_Union[Cron, _Mapping]] = ..., kickoff_time_input_arg: _Optional[str] = ...) -> None: ...

class ArtifactTrigger(_message.Message):
    __slots__ = ["artifact_name", "version", "input_arg", "partitions", "partition_input_args", "project", "domain"]
    class PartitionsEntry(_message.Message):
        __slots__ = ["key", "value"]
        KEY_FIELD_NUMBER: _ClassVar[int]
        VALUE_FIELD_NUMBER: _ClassVar[int]
        key: str
        value: str
        def __init__(self, key: _Optional[str] = ..., value: _Optional[str] = ...) -> None: ...
    class PartitionInputArgsEntry(_message.Message):
        __slots__ = ["key", "value"]
        KEY_FIELD_NUMBER: _ClassVar[int]
        VALUE_FIELD_NUMBER: _ClassVar[int]
        key: str
        value: str
        def __init__(self, key: _Optional[str] = ..., value: _Optional[str] = ...) -> None: ...
    ARTIFACT_NAME_FIELD_NUMBER: _ClassVar[int]
    VERSION_FIELD_NUMBER: _ClassVar[int]
    INPUT_ARG_FIELD_NUMBER: _ClassVar[int]
    PARTITIONS_FIELD_NUMBER: _ClassVar[int]
    PARTITION_INPUT_ARGS_FIELD_NUMBER: _ClassVar[int]
    PROJECT_FIELD_NUMBER: _ClassVar[int]
    DOMAIN_FIELD_NUMBER: _ClassVar[int]
    artifact_name: str
    version: str
    input_arg: str
    partitions: _containers.ScalarMap[str, str]
    partition_input_args: _containers.ScalarMap[str, str]
    project: str
    domain: str
    def __init__(self, artifact_name: _Optional[str] = ..., version: _Optional[str] = ..., input_arg: _Optional[str] = ..., partitions: _Optional[_Mapping[str, str]] = ..., partition_input_args: _Optional[_Mapping[str, str]] = ..., project: _Optional[str] = ..., domain: _Optional[str] = ...) -> None: ...

class TriggerAutomationSpec(_message.Message):
    __slots__ = ["type", "schedule", "artifact", "concurrency_policy"]
    TYPE_FIELD_NUMBER: _ClassVar[int]
    SCHEDULE_FIELD_NUMBER: _ClassVar[int]
    ARTIFACT_FIELD_NUMBER: _ClassVar[int]
    CONCURRENCY_POLICY_FIELD_NUMBER: _ClassVar[int]
    type: TriggerAutomationSpecType
    schedule: Schedule
    artifact: ArtifactTrigger
    concurrency_policy: ConcurrencyPolicy
    def __init__(self, type: _Optional[_Union[TriggerAutomationSpecType, str]] = ..., schedule: _Optional[_Union[Schedule, _Mapping]] = ..., artifact: _Optional[_Union[ArtifactTrigger, _Mapping]] = ..., concurrency_policy: _Optional[_Union[ConcurrencyPolicy, _Mapping]] = ...) -> None: ...

class ConcurrencyPolicy(_message.Message):
    __slots__ = ["max", "behavior"]
    MAX_FIELD_NUMBER: _ClassVar[int]
    BEHAVIOR_FIELD_NUMBER: _ClassVar[int]
    max: int
    behavior: ConcurrencyLimitBehavior
    def __init__(self, max: _Optional[int] = ..., behavior: _Optional[_Union[ConcurrencyLimitBehavior, str]] = ...) -> None: ...

class NamedLiteral(_message.Message):
    __slots__ = ["name", "value"]
    NAME_FIELD_NUMBER: _ClassVar[int]
    VALUE_FIELD_NUMBER: _ClassVar[int]
    name: str
    value: _literals_pb2.Literal
    def __init__(self, name: _Optional[str] = ..., value: _Optional[_Union[_literals_pb2.Literal, _Mapping]] = ...) -> None: ...

class OutputReferences(_message.Message):
    __slots__ = ["output_uri", "report_uri"]
    OUTPUT_URI_FIELD_NUMBER: _ClassVar[int]
    REPORT_URI_FIELD_NUMBER: _ClassVar[int]
    output_uri: str
    report_uri: str
    def __init__(self, output_uri: _Optional[str] = ..., report_uri: _Optional[str] = ...) -> None: ...

class Inputs(_message.Message):
    __slots__ = ["literals", "context"]
    LITERALS_FIELD_NUMBER: _ClassVar[int]
    CONTEXT_FIELD_NUMBER: _ClassVar[int]
    literals: _containers.RepeatedCompositeFieldContainer[NamedLiteral]
    context: _containers.RepeatedCompositeFieldContainer[_literals_pb2.KeyValuePair]
    def __init__(self, literals: _Optional[_Iterable[_Union[NamedLiteral, _Mapping]]] = ..., context: _Optional[_Iterable[_Union[_literals_pb2.KeyValuePair, _Mapping]]] = ...) -> None: ...

class ActionOverridesData(_message.Message):
    __slots__ = ["input_uris", "code_bundles", "ancestor_actions"]
    class InputUrisEntry(_message.Message):
        __slots__ = ["key", "value"]
        KEY_FIELD_NUMBER: _ClassVar[int]
        VALUE_FIELD_NUMBER: _ClassVar[int]
        key: str
        value: str
        def __init__(self, key: _Optional[str] = ..., value: _Optional[str] = ...) -> None: ...
    class CodeBundlesEntry(_message.Message):
        __slots__ = ["key", "value"]
        KEY_FIELD_NUMBER: _ClassVar[int]
        VALUE_FIELD_NUMBER: _ClassVar[int]
        key: str
        value: ActionCodeBundle
        def __init__(self, key: _Optional[str] = ..., value: _Optional[_Union[ActionCodeBundle, _Mapping]] = ...) -> None: ...
    INPUT_URIS_FIELD_NUMBER: _ClassVar[int]
    CODE_BUNDLES_FIELD_NUMBER: _ClassVar[int]
    ANCESTOR_ACTIONS_FIELD_NUMBER: _ClassVar[int]
    input_uris: _containers.ScalarMap[str, str]
    code_bundles: _containers.MessageMap[str, ActionCodeBundle]
    ancestor_actions: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, input_uris: _Optional[_Mapping[str, str]] = ..., code_bundles: _Optional[_Mapping[str, ActionCodeBundle]] = ..., ancestor_actions: _Optional[_Iterable[str]] = ...) -> None: ...

class ActionCodeBundle(_message.Message):
    __slots__ = ["tgz", "version"]
    TGZ_FIELD_NUMBER: _ClassVar[int]
    VERSION_FIELD_NUMBER: _ClassVar[int]
    tgz: str
    version: str
    def __init__(self, tgz: _Optional[str] = ..., version: _Optional[str] = ...) -> None: ...

class ProducedArtifact(_message.Message):
    __slots__ = ["output", "name", "version", "info", "type", "parent_artifacts", "partitions", "time_partition"]
    OUTPUT_FIELD_NUMBER: _ClassVar[int]
    NAME_FIELD_NUMBER: _ClassVar[int]
    VERSION_FIELD_NUMBER: _ClassVar[int]
    INFO_FIELD_NUMBER: _ClassVar[int]
    TYPE_FIELD_NUMBER: _ClassVar[int]
    PARENT_ARTIFACTS_FIELD_NUMBER: _ClassVar[int]
    PARTITIONS_FIELD_NUMBER: _ClassVar[int]
    TIME_PARTITION_FIELD_NUMBER: _ClassVar[int]
    output: str
    name: str
    version: str
    info: _artifact_id_pb2.ArtifactInfo
    type: _types_pb2.LiteralType
    parent_artifacts: _containers.RepeatedCompositeFieldContainer[_artifact_id_pb2.ArtifactVersionId]
    partitions: _artifact_id_pb2.Partitions
    time_partition: _artifact_id_pb2.TimePartition
    def __init__(self, output: _Optional[str] = ..., name: _Optional[str] = ..., version: _Optional[str] = ..., info: _Optional[_Union[_artifact_id_pb2.ArtifactInfo, _Mapping]] = ..., type: _Optional[_Union[_types_pb2.LiteralType, _Mapping]] = ..., parent_artifacts: _Optional[_Iterable[_Union[_artifact_id_pb2.ArtifactVersionId, _Mapping]]] = ..., partitions: _Optional[_Union[_artifact_id_pb2.Partitions, _Mapping]] = ..., time_partition: _Optional[_Union[_artifact_id_pb2.TimePartition, _Mapping]] = ...) -> None: ...

class Outputs(_message.Message):
    __slots__ = ["literals", "produced_artifacts"]
    LITERALS_FIELD_NUMBER: _ClassVar[int]
    PRODUCED_ARTIFACTS_FIELD_NUMBER: _ClassVar[int]
    literals: _containers.RepeatedCompositeFieldContainer[NamedLiteral]
    produced_artifacts: _containers.RepeatedCompositeFieldContainer[ProducedArtifact]
    def __init__(self, literals: _Optional[_Iterable[_Union[NamedLiteral, _Mapping]]] = ..., produced_artifacts: _Optional[_Iterable[_Union[ProducedArtifact, _Mapping]]] = ...) -> None: ...
