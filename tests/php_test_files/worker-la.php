<?php

declare(strict_types=1);

require __DIR__ . '/vendor/autoload.php';

use Temporal\Tests\Activity\SimpleLocalActivity;
use Temporal\Tests\Workflow\ChildStubWorkflow;
use Temporal\Tests\Workflow\WithChildStubWorkflow;
use Temporal\Tests\Workflow\WithChildWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\ActivityStubWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\BinaryWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\CanceledMidflightWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\CanceledNestedWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\CanceledScopeWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\CanceledSingleScopeWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\CanceledWithCompensationWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\CanceledWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\ChainedWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\ContinuableWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\ParallelScopesWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\ProtoPayloadWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\SagaWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\SideEffectWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\SimpleDTOWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\SimpleWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\TimerWorkflow;
use Temporal\Tests\WorkflowWithLocalActivity\WorkflowWithSequence;
use Temporal\Tests\WorkflowWithLocalActivity\WorkflowWithSignaledSteps;

$factory = \Temporal\WorkerFactory::create();

$worker = $factory->newWorker('default');

$worker->registerWorkflowTypes(
    ActivityStubWorkflow::class,
    BinaryWorkflow::class,
    CanceledMidflightWorkflow::class,
    CanceledNestedWorkflow::class,
    CanceledScopeWorkflow::class,
    CanceledSingleScopeWorkflow::class,
    CanceledWithCompensationWorkflow::class,
    CanceledWorkflow::class,
    ChainedWorkflow::class,
    ContinuableWorkflow::class,
    ParallelScopesWorkflow::class,
    ProtoPayloadWorkflow::class,
    SagaWorkflow::class,
    SideEffectWorkflow::class,
    SimpleDTOWorkflow::class,
    SimpleWorkflow::class,
    TimerWorkflow::class,
    WorkflowWithSequence::class,
    WorkflowWithSignaledSteps::class,
    WithChildWorkflow::class,
    WithChildStubWorkflow::class,
    ChildStubWorkflow::class,
);

$worker->registerActivity(SimpleLocalActivity::class);

$factory->run();
