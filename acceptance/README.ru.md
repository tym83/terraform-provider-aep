# Приёмочные тесты

Приёмочные тесты в `internal/provider/acceptance_test.go` запускают настоящий Terraform CLI против настоящей установки AEP. Они создают объекты, поэтому запускаются только на тестовом стенде, никогда на продуктиве и никогда по умолчанию: Go пропускает их, пока не задано `TF_ACC=1`, а каждый тест вдобавок пропускает себя, пока не заданы нужные ему переменные окружения. Все создаваемые объекты называются `tfacc-<случайная строка>` и удаляются в конце теста.

Английская версия: [README.md](README.md).

## Тесты и их настройки

| Тест | Включается | Что проверяет |
|---|---|---|
| `TestAccRateCard` | `AEP_ACC_RATE_CARD=1`, подключение к управляющему кластеру | создание, импорт, обновление состояния без расхождений, пересоздание неизменяемой версии тарифа, отказ защиты от удаления, удаление. Тариф действует с 2099 года и поэтому не влияет на расчёт реального потребления. |
| `TestAccOpenChoreoDeclarations` | `AEP_ACC_ORGANIZATION`, подключение к OpenChoreo | проект, компонент и привязка к непродуктивному окружению в существующей тестовой организации; эквивалентный JSON в параметрах не даёт изменений в плане; импорт; отказ при привязке к защищённому окружению. |
| `TestAccFluxOwnedOrganizationRefused` | `AEP_ACC_FLUX_ORGANIZATION`, подключение к управляющему кластеру | импорт организации, которой управляет репозиторий платформы, завершается отказом GitOps. |
| `TestAccDataSources` | `AEP_ACC_ORGANIZATION`, подключение к управляющему кластеру; read API и токен необязательны | `aep_organization` и `aep_environments`, а при наличии read API также `aep_me`, `aep_services` и `aep_compliance`. |
| `TestAccChangeRequestReceipt` | `AEP_ACC_CHANGE_REQUESTS=1`, `AEP_ACC_CHANGE_PROJECT`, `AEP_ACC_CHANGE_COMPONENT`, Change API и токен человека | заявка на продвижение в продуктив отражается как ожидающая согласования, а два одинаковых объявления приводят к одной заявке. Заявка остаётся в AEP как запись аудита, и в её обосновании согласующих просят её отклонить. |
| `TestAccOrganizationLifecycle` | `AEP_ACC_ORGANIZATION_LIFECYCLE=1`, подключение к управляющему кластеру | полный жизненный цикл небольшой организации: создание, обновление на месте, отказ защиты при смене неизменяемого профиля, импорт, удаление. Тест создаёт тенанты и кластер, поэтому включайте его, только когда на стенде хватает ресурсов. |

Остальные настройки имеют значения по умолчанию: `AEP_ACC_NONPROD_ENV` (`dev`), `AEP_ACC_PROD_ENV` (`prod`), `AEP_ACC_COMPONENT_TYPE` (`deployment/aep-worker`), `AEP_ACC_CONTROL_PLANE` (`aepcp`), `AEP_ACC_K8S_VERSION` (`v1.35`), `AEP_ACC_INSTANCE_TYPE` (`u1.medium`).

Подключения задаются собственными переменными провайдера: `AEP_KUBE_CONFIG_PATH` и `AEP_KUBE_CONTEXT` для управляющего кластера, `AEP_OPENCHOREO_KUBE_CONFIG_PATH` для плоскости управления OpenChoreo, `AEP_CHANGE_API_URL`, `AEP_READ_API_URL` и одна из переменных `AEP_OIDC_TOKEN`, `AEP_OIDC_TOKEN_FILE` или `AEP_OIDC_TOKEN_COMMAND` для токена человека.

## Запуск внутри кластера

Скрипт `acceptance/incluster/launch.sh` запускает тесты как задание (Job) на стенде, поэтому на ноутбуке ничего тяжёлого не выполняется и собирать образ контейнера не нужно. Задание использует публичный образ `golang:<версия>`, клонирует этот репозиторий на указанной ветке или теге, скачивает Terraform CLI, сверяет его с опубликованными контрольными суммами SHA256 и выполняет `go test -run '^TestAcc'`. Скрипт возвращает управление сразу после создания задания, а команды `status` и `logs` работают из любой следующей сессии.

```sh
cat > /tmp/tfacc.env <<'ENV'
AEP_ACC_RATE_CARD=1
AEP_ACC_ORGANIZATION=acme
AEP_ACC_FLUX_ORGANIZATION=globex
AEP_OPENCHOREO_KUBE_CONFIG_PATH=/inputs/aepcp.kubeconfig
AEP_READ_API_URL=https://read.example.org
AEP_CHANGE_API_URL=https://change.example.org
AEP_OIDC_TOKEN_COMMAND=/inputs/oidc-token.sh alice
ENV

AEP_TFACC_ENV_FILE=/tmp/tfacc.env \
AEP_TFACC_INPUT_FILES=/path/to/aepcp.kubeconfig:/path/to/oidc-token.sh \
  acceptance/incluster/launch.sh codex/initial-provider

acceptance/incluster/launch.sh status
acceptance/incluster/launch.sh logs
```

Скрипт обращается к управляющему кластеру через `AEP_TFACC_KUBECONFIG` (по умолчанию `~/workshop.txt`) и `AEP_TFACC_CONTEXT` (по умолчанию `admin@workshop`). Он меняет только пространство имён `aep-tfacc`, а также ClusterRole и ClusterRoleBinding `aep-tfacc-runner`. Эта роль даёт доступ только к объектам `aep.aenix.io`, и под использует её как учётную запись в управляющем кластере через проецируемый токен ServiceAccount. Файл с переменными сохраняется в ConfigMap, поэтому секретов в нём быть не должно. Файлы из `AEP_TFACC_INPUT_FILES` попадают в секрет `aep-tfacc-inputs` и монтируются в `/inputs`; kubeconfig с плагинами exec или auth-provider отклоняются, потому что такие плагины не могут работать внутри пода. Содержимое входных файлов скрипт никогда не выводит. Пространство имён помечено `cozystack.io/system: "true"`: без этой метки сетевые политики тенантов стенда не пропускают запросы к API плоскости управления.

Журнал заканчивается теми же итоговыми строками, что и у сквозных тестов AEP (`pass=N fail=N skip=N` и `runner_exit=N`); запуск, в котором не выполнилось ни одного теста, считается неудачным.

## Запуск через сквозной раннер AEP

Скрипт `cozystack-enterprise/stand/e2e-incluster.sh` запускает сквозные тесты `tym83/aep` и клонирует только этот репозиторий, поэтому без доработки тесты провайдера он не выполнит. При этом в его задании уже есть всё, что нужно тестам провайдера, и `acceptance/incluster/runner.sh` понимает ту же структуру входных файлов. Чтобы запускать тесты провайдера оттуда, раннеру достаточно добавить один шаг после предварительной проверки с такими настройками:

| Настройка провайдера | Значение в задании сквозных тестов |
|---|---|
| `AEP_KUBE_CONFIG_PATH` | `/work/management.kubeconfig` (его пишет предварительная проверка по проецируемому токену ServiceAccount) |
| `AEP_OPENCHOREO_KUBE_CONFIG_PATH` | `/inputs/state/tenant-aepdev-cp-aepcp.kubeconfig` (адрес сервера заменён на `https://kubernetes-aepcp.tenant-aepdev-cp.svc:6443`) |
| `AEP_OIDC_TOKEN_COMMAND` | `/inputs/state/oidc-token.sh <разработчик тестовой организации>` |
| `AEP_CHANGE_API_URL`, `AEP_READ_API_URL` | адреса Change API и read API из `state/e2e-config.yaml` |
| `AEP_ACC_*` | как в таблице выше |

Сам шаг выглядит так: `PROVIDER_REF=<ветка> RUN_PATTERN='^TestAcc' TF_VERSION=1.17.3 TFACC_LOGGING=1 bash runner.sh` из этого каталога. Раз `AEP_KUBE_CONFIG_PATH` задан, `runner.sh` использует указанный kubeconfig и не пишет собственный, а `TFACC_LOGGING=1` отключает его обёртку журнала, так что действуют журнал и итоги сквозного раннера. Пока такого шага нет, поддерживаемый способ запуска — `launch.sh`.
